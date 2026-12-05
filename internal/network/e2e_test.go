// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package network

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/vishvananda/netlink"
)

// A real network on this host: bridge, firewall table and a DHCP exchange
// over a veth pair standing in for a VM's tap. Needs root (`just test-e2e`).
func TestE2ENetwork(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const (
		bridge = "sp-e2etest"
		port   = "sp-e2e-port" // the bridge's side, like a tap
		client = "sp-e2e-cli"
	)
	subnet := netip.MustParsePrefix("10.213.77.0/24")

	_ = Down(bridge) // leftovers of a run that died
	if l, err := netlink.LinkByName(port); err == nil {
		_ = netlink.LinkDel(l)
	}

	for _, nat := range []bool{true, false} {
		name := map[bool]string{true: "nat", false: "isolated"}[nat]
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			// Stand in for systemd to learn when the network is ready.
			sock := filepath.Join(dir, "notify")
			ready, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
			if err != nil {
				t.Fatal(err)
			}
			defer ready.Close()
			t.Setenv("NOTIFY_SOCKET", sock)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- Run(ctx, Config{
					Bridge: bridge, Subnet: subnet, NAT: nat,
					LeaseFile: filepath.Join(dir, "leases.json"), Logf: t.Logf,
				})
			}()

			buf := make([]byte, 64)
			_ = ready.SetReadDeadline(time.Now().Add(10 * time.Second))
			n, err := ready.Read(buf)
			if err != nil || string(buf[:n]) != "READY=1" {
				select {
				case runErr := <-done:
					t.Fatalf("network failed to start: %v", runErr)
				default:
					t.Fatalf("no ready notification: %q, %v", buf[:n], err)
				}
			}

			if !hasTable(t, tableName(bridge)) {
				t.Errorf("nftables table %s is missing", tableName(bridge))
			}

			// Rules that something else removes come back: the table as a
			// whole, as `nft flush ruleset` would take it, then only what is
			// in it, as `nft flush table` would, then a chain made again on
			// no hook, where it would see no packet.
			tb := &nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)}
			for _, tc := range []struct {
				what   string
				remove func(c *nftables.Conn)
			}{
				{"table", func(c *nftables.Conn) { c.DelTable(tb) }},
				{"rules", func(c *nftables.Conn) { c.FlushTable(tb) }},
				{"hook", func(c *nftables.Conn) {
					c.DelChain(&nftables.Chain{Table: tb, Name: "forward"})
					c.AddChain(&nftables.Chain{Table: tb, Name: "forward"})
				}},
			} {
				nc, err := nftables.New()
				if err != nil {
					t.Fatal(err)
				}
				if tc.what == "hook" {
					nc.FlushTable(tb) // a chain with rules in it cannot be deleted
				}
				tc.remove(nc)
				if err := nc.Flush(); err != nil {
					t.Fatalf("%s: %v", tc.what, err)
				}
				// Removing them is done by the time Flush returns, so finding
				// them whole from here on is the daemon's doing.
				deadline := time.Now().Add(5 * time.Second)
				for {
					ok, err := firewallIntact(bridge, nat)
					if err == nil && ok {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: the rules did not come back (intact %v, %v)", tc.what, ok, err)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}

			veth := &netlink.Veth{LinkAttrs: netlink.NewLinkAttrs(), PeerName: client}
			veth.Name = port
			if err := netlink.LinkAdd(veth); err != nil {
				t.Fatal(err)
			}
			defer netlink.LinkDel(veth)
			attachCtx, attachCancel := context.WithTimeout(ctx, 5*time.Second)
			defer attachCancel()
			if err := AttachTap(attachCtx, port, bridge); err != nil {
				t.Fatal(err)
			}
			peer, err := netlink.LinkByName(client)
			if err != nil {
				t.Fatal(err)
			}
			if err := netlink.LinkSetUp(peer); err != nil {
				t.Fatal(err)
			}

			c, err := nclient4.New(client, nclient4.WithTimeout(3*time.Second), nclient4.WithRetry(5))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			lease, err := c.Request(ctx)
			if err != nil {
				t.Fatalf("no DHCP lease: %v", err)
			}
			got, _ := netip.AddrFromSlice(lease.ACK.YourIPAddr.To4())
			if !subnet.Contains(got) {
				t.Errorf("leased %s, outside %s", got, subnet)
			}
			if routers := lease.ACK.Router(); nat != (len(routers) == 1) {
				t.Errorf("nat=%v but routers = %v", nat, routers)
			}
			t.Logf("leased %s", got)

			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("shutdown: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("network did not shut down")
			}
			if _, err := netlink.LinkByName(bridge); !isNotFound(err) {
				t.Errorf("bridge still present after shutdown: %v", err)
			}
			if hasTable(t, tableName(bridge)) {
				t.Errorf("nftables table still present after shutdown")
			}
		})
	}
}

func hasTable(t *testing.T, name string) bool {
	t.Helper()
	c, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tables, err := c.ListTablesOfFamily(nftables.TableFamilyINet)
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range tables {
		if tb.Name == name {
			return true
		}
	}
	return false
}
