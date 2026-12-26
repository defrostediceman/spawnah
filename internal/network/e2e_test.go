// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// A real network on this host: bridge, firewall table and a DHCP exchange
// over a veth pair standing in for a VM's tap.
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

	_ = Down(bridge, "") // leftovers of a run that died
	if l, err := netlink.LinkByName(port); err == nil {
		_ = netlink.LinkDel(l)
	}

	for _, mode := range []Mode{NAT, Routed, Isolated} {
		name, nat := mode.String(), mode != Isolated
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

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
			var guests atomic.Pointer[[]Guest]
			go func() {
				done <- Run(ctx, Config{
					Bridge: bridge, Subnet: subnet, Mode: mode,
					LeaseFile: filepath.Join(dir, "leases.json"), Logf: t.Logf,
					Guests: func() ([]Guest, error) {
						if g := guests.Load(); g != nil {
							return *g, nil
						}
						return nil, nil
					},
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

			// Rules that something else removes, wholly or in part, come back.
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
					ok, err := firewallIntact(firewall{bridge: bridge, subnet: subnet, mode: mode})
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
			// The guest's port is held to the guest's MAC from the next look.
			own := net.HardwareAddr{0x02, 0, 0, 0, 0xe2, 0xe0}
			for i := 0; ; i++ {
				_ = netlink.LinkSetDown(peer)
				if err := netlink.LinkSetHardwareAddr(peer, own); err != nil {
					t.Fatal(err)
				}
				if err := netlink.LinkSetUp(peer); err != nil {
					t.Fatal(err)
				}
				time.Sleep(300 * time.Millisecond)
				if now, err := netlink.LinkByName(client); err == nil && now.Attrs().HardwareAddr.String() == own.String() {
					break
				}
				if i == 10 {
					t.Fatal("the test guest's MAC would not stay set")
				}
			}
			guests.Store(&[]Guest{{Port: port, MAC: own.String()}})
			deadline := time.Now().Add(5 * time.Second)
			for !guardIntact(bridge, []guardRule{{port: port, mac: own}}, false) {
				if time.Now().After(deadline) {
					t.Fatal("the guard's rules for the guest did not appear")
				}
				time.Sleep(100 * time.Millisecond)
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

			// Under another MAC the same port gets nothing through: not even
			// a request for an address.
			other := net.HardwareAddr{0x02, 0, 0, 0, 0xbe, 0xef}
			setMAC := func(mac net.HardwareAddr) {
				t.Helper()
				for _, step := range []func() error{
					func() error { return netlink.LinkSetDown(peer) },
					func() error { return netlink.LinkSetHardwareAddr(peer, mac) },
					func() error { return netlink.LinkSetUp(peer) },
				} {
					if err := step(); err != nil {
						t.Fatal(err)
					}
				}
			}
			setMAC(other)
			spoof, err := nclient4.New(client, nclient4.WithTimeout(time.Second), nclient4.WithRetry(2), nclient4.WithHWAddr(other))
			if err != nil {
				t.Fatal(err)
			}
			if lease, err := spoof.Request(ctx); err == nil {
				t.Errorf("a frame from another MAC got through the guest's port: leased %s", lease.ACK.YourIPAddr)
			}
			spoof.Close()
			setMAC(own)
			// The rules come back if removed, as the network's own do.
			nc, err := nftables.New()
			if err != nil {
				t.Fatal(err)
			}
			nc.DelTable(&nftables.Table{Family: nftables.TableFamilyBridge, Name: tableName(bridge)})
			if err := nc.Flush(); err != nil {
				t.Fatal(err)
			}
			deadline = time.Now().Add(5 * time.Second)
			leased, _ := netip.AddrFromSlice(lease.ACK.YourIPAddr.To4())
			for !guardIntact(bridge, []guardRule{{port: port, mac: own, ips: []netip.Addr{leased}}}, false) {
				if time.Now().After(deadline) {
					t.Fatal("the guard's rules did not come back")
				}
				time.Sleep(100 * time.Millisecond)
			}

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
			if nc, err := nftables.New(); err == nil {
				tables, _ := nc.ListTablesOfFamily(nftables.TableFamilyBridge)
				for _, tb := range tables {
					if tb.Name == tableName(bridge) {
						t.Errorf("the guard's table is still present after shutdown")
					}
				}
			}
		})
	}
}

func TestE2EFirewallRulesRoundTrip(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const bridge = "sp-fwtest"
	subnet := netip.MustParsePrefix("10.199.0.0/24")
	t.Cleanup(func() {
		_ = removeFirewall(bridge)
		_ = removeGuard(bridge)
	})
	if err := applyFirewall(firewall{bridge: bridge, mode: Switch}); err != nil {
		t.Fatal(err)
	}
	if ok, err := firewallIntact(firewall{bridge: bridge, mode: Switch}); err != nil || !ok {
		t.Fatalf("switch: intact %v, %v", ok, err)
	}
	for _, mode := range []Mode{NAT, Routed, Isolated} {
		for _, apart := range []bool{false, true} {
			fw := firewall{bridge: bridge, subnet: subnet, mode: mode, apart: apart}
			if err := applyFirewall(fw); err != nil {
				t.Fatal(err)
			}
			ok, err := firewallIntact(fw)
			if err != nil || !ok {
				t.Fatalf("%v apart %v: intact %v, %v", mode, apart, ok, err)
			}
		}
	}
	for _, mode := range []Mode{NAT, Routed} {
		fw := firewall{bridge: bridge, subnet: subnet, mode: mode, block: Block{Nets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}},
			dns: []netip.Addr{netip.MustParseAddr("10.0.0.1")}}
		for _, fw.block.Host = range []bool{false, true} {
			if err := applyFirewall(fw); err != nil {
				t.Fatal(err)
			}
			if ok, err := firewallIntact(fw); err != nil || !ok {
				t.Fatalf("%v, blocking %+v: intact %v, %v", mode, fw.block, ok, err)
			}
		}
	}
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	rules := []guardRule{{port: "vt-a", mac: mac, ips: []netip.Addr{netip.MustParseAddr("10.199.0.9")}}}
	if err := applyGuard(bridge, rules, true); err != nil {
		t.Fatal(err)
	}
	if !guardIntact(bridge, rules, true) {
		t.Fatal("guard rules did not read back as they were written")
	}
	rules[0].ips = nil
	if guardIntact(bridge, rules, true) {
		t.Fatal("a guard with a different address still counted as intact")
	}
}

// A bridge adopted from a network of another mode, left up by a daemon that
// exited without taking it down, loses what that mode set.
func TestE2EModeChangeOnAnAdoptedBridge(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const b = "sp-e2emode"
	_ = Down(b, "")
	t.Cleanup(func() { _ = Down(b, "") })
	arp := func() string {
		v, _ := os.ReadFile("/proc/sys/net/ipv4/conf/" + b + "/arp_ignore")
		return string(v)
	}
	if err := ensureBridge(b, "", netip.Prefix{}); err != nil || arp() != "8\n" {
		t.Fatalf("switch: %v, arp_ignore %q", err, arp())
	}
	if err := ensureBridge(b, "", netip.MustParsePrefix("10.213.78.1/24")); err != nil || arp() != "0\n" {
		t.Fatalf("nat after a switch: %v, arp_ignore %q", err, arp())
	}
	if err := applyGuard(b, nil, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, Config{Bridge: b, Mode: Switch}) }()
	deadline := time.Now().Add(10 * time.Second)
	for !hasTable(t, tableName(b)) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	c, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tables, err := c.ListTablesOfFamily(nftables.TableFamilyBridge)
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range tables {
		if tb.Name == tableName(b) {
			t.Error("the guard of the network before is still there")
		}
	}
	if link, err := netlink.LinkByName(b); err != nil {
		t.Fatal(err)
	} else if addrs, _ := netlink.AddrList(link, netlink.FAMILY_V4); len(addrs) != 0 {
		t.Errorf("addresses left: %v", addrs)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// Two switches at once, each a bridge with no address of the host's and its
// rules, gone again at the stop.
func TestE2ESwitch(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	bridges := []string{"sp-e2esw1", "sp-e2esw2"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, len(bridges))
	for _, b := range bridges {
		_ = Down(b, "")
		go func() { done <- Run(ctx, Config{Bridge: b, Mode: Switch}) }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, b := range bridges {
		for !hasTable(t, tableName(b)) {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not come up", b)
			}
			time.Sleep(50 * time.Millisecond)
		}
		link, err := netlink.LinkByName(b)
		if err != nil {
			t.Fatal(err)
		}
		if addrs, _ := netlink.AddrList(link, netlink.FAMILY_V4); len(addrs) != 0 {
			t.Errorf("%s has addresses %v", b, addrs)
		}
		if v, _ := os.ReadFile("/proc/sys/net/ipv4/conf/" + b + "/arp_ignore"); string(v) != "8\n" {
			t.Errorf("%s: arp_ignore %q", b, v)
		}
	}
	cancel()
	for range bridges {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for _, b := range bridges {
		if _, err := netlink.LinkByName(b); err == nil || hasTable(t, tableName(b)) {
			t.Errorf("%s left behind", b)
		}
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

// A network's DHCP server keeps port 67 on its own bridge and on no other: a
// DHCP server of the host's, such as systemd-networkd's, still starts on
// another.
func TestE2EDHCPPort(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const own, other = "sp-e2edhcp1", "sp-e2edhcp2"
	clean := func() {
		for _, name := range []string{own, other} {
			if l, err := netlink.LinkByName(name); err == nil {
				_ = netlink.LinkDel(l)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	for name, addr := range map[string]string{own: "10.213.78.1/24", other: "10.213.79.1/24"} {
		br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}
		a, err := netlink.ParseAddr(addr)
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{netlink.LinkAdd(br), netlink.AddrAdd(br, a), netlink.LinkSetUp(br)} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	pool, err := NewPool(netip.MustParsePrefix("10.213.78.0/24"), filepath.Join(t.TempDir(), "leases"), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	srv, _, err := newDHCPServer(pool, false, false, t.Logf).serve(own)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// As networkd binds: to any address, on one interface.
	bind := func(name string) error {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		if err := unix.BindToDevice(fd, name); err != nil {
			t.Fatal(err)
		}
		return unix.Bind(fd, &unix.SockaddrInet4{Port: 67})
	}
	if err := bind(other); err != nil {
		t.Errorf("port 67 on another bridge: %v", err)
	}
	if err := bind(own); !errors.Is(err, unix.EADDRINUSE) {
		t.Errorf("port 67 on its own bridge is not held: %v", err)
	}
}

// A bridge is labelled its network's. One labelled another's is refused, and
// left alone by Down; one with no label, an older spawnah's, is taken.
func TestE2EBridgeOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const b = "sp-e2eowner"
	_ = Down(b, "")
	t.Cleanup(func() { _ = Down(b, "") })
	if err := ensureBridge(b, "spawnah:victim/lan", netip.Prefix{}); err != nil {
		t.Fatal(err)
	}
	if got, err := BridgeOwner(b); err != nil || got != "spawnah:victim/lan" {
		t.Fatalf("label %q %v", got, err)
	}
	if err := ensureBridge(b, "spawnah:victim/lan", netip.Prefix{}); err != nil {
		t.Errorf("its own again: %v", err)
	}
	if err := ensureBridge(b, "spawnah:other/clash", netip.Prefix{}); err == nil || !strings.Contains(err.Error(), "clash") {
		t.Errorf("another's: %v", err)
	}
	if err := Down(b, "spawnah:other/clash"); err != nil {
		t.Fatal(err)
	}
	// A daemon of an older unit, which has no owner, leaves a labelled
	// bridge too.
	if err := down(b, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := netlink.LinkByName(b); err != nil {
		t.Fatalf("Down took another's bridge: %v", err)
	}
	// An older spawnah's bridge has no label.
	l, err := netlink.LinkByName(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetAlias(l, ""); err != nil {
		t.Fatal(err)
	}
	if err := ensureBridge(b, "spawnah:victim/lan", netip.Prefix{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := BridgeOwner(b); got != "spawnah:victim/lan" {
		t.Errorf("unlabelled bridge not labelled: %q", got)
	}
	if err := Down(b, "spawnah:victim/lan"); err != nil {
		t.Fatal(err)
	}
	if _, err := netlink.LinkByName(b); !isNotFound(err) {
		t.Errorf("its own Down left the bridge: %v", err)
	}
}

// A tap that is on no bridge is put back on its own, each by itself: when the
// bridge is removed and made again, or drops it and stays. One moved to another
// bridge, or set down, is left as it is.
func TestE2ERejoin(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const (
		one, two, other = "sp-e2erj1", "sp-e2erj2", "sp-e2erj3"
		tapA, tapB      = "sp-e2erja", "sp-e2erjb"
	)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	del := func(name string) {
		if l, err := netlink.LinkByName(name); err == nil {
			must(netlink.LinkDel(l))
		}
	}
	clean := func() {
		for _, name := range []string{one, two, other, tapA, tapB} {
			del(name)
		}
	}
	clean()
	t.Cleanup(clean)
	add := func(l netlink.Link) netlink.Link {
		t.Helper()
		must(netlink.LinkAdd(l))
		return l
	}
	bridge := func(name string) netlink.Link {
		return add(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}})
	}
	for _, name := range []string{one, two, other} {
		bridge(name)
	}
	for _, name := range []string{tapA, tapB} {
		add(&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: name}, Mode: netlink.TUNTAP_MODE_TAP})
	}
	link := func(name string) netlink.Link {
		t.Helper()
		l, err := netlink.LinkByName(name)
		must(err)
		return l
	}
	on := func(tap string) string {
		t.Helper()
		i := link(tap).Attrs().MasterIndex
		if i == 0 {
			return ""
		}
		l, err := netlink.LinkByIndex(i)
		must(err)
		return l.Attrs().Name
	}

	lines := make(chan string, 100)
	const every = 20 * time.Millisecond
	keep := func() (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			KeepOnBridges(ctx, []Card{{Tap: tapA, Bridge: one}, {Tap: tapB, Bridge: two}, {Tap: "sp-e2erjx", Bridge: one}}, every,
				func(format string, a ...any) { lines <- fmt.Sprintf(format, a...) })
		}()
		return func() { cancel(); <-done }
	}
	stop := keep()
	t.Cleanup(func() { stop() })
	settle := func() { time.Sleep(10 * every) }
	expect := func(what, a, b string, logged ...string) {
		t.Helper()
		settle()
		if gotA, gotB := on(tapA), on(tapB); gotA != a || gotB != b {
			t.Errorf("%s: on %q and %q, want %q and %q", what, gotA, gotB, a, b)
		}
		for _, want := range logged {
			select {
			case got := <-lines:
				if got != want {
					t.Errorf("%s: logged %q, want %q", what, got, want)
				}
			default:
				t.Errorf("%s: did not log %q", what, want)
			}
		}
		select {
		case got := <-lines:
			t.Errorf("%s: logged %q too", what, got)
		default:
		}
	}
	back := func(br, tap string) string { return tap + " was on no bridge: it is back on " + br }

	// Down, as vmspawn makes them: that is tap-attach's to do.
	expect("before they are attached", "", "")
	must(AttachTap(t.Context(), tapA, one))
	must(AttachTap(t.Context(), tapB, two))
	expect("attached", one, two)

	del(one)
	expect("the first bridge gone", "", two)
	// Something else of the name is not the bridge.
	add(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: one}})
	expect("a dummy in its place", "", two)
	del(one)
	bridge(one)
	expect("made again", one, two, back(one, tapA))
	if link(tapA).Attrs().Flags&net.FlagUp == 0 {
		t.Error("the tap is down")
	}

	del(one)
	del(two)
	bridge(two)
	bridge(one)
	got := map[string]bool{}
	for range 2 {
		select {
		case line := <-lines:
			got[line] = true
		case <-time.After(5 * time.Second):
		}
	}
	if !got[back(one, tapA)] || !got[back(two, tapB)] {
		t.Errorf("both made again: logged %v", got)
	}
	expect("both made again", one, two)

	// As NetworkManager does when a bridge that is up is activated again.
	must(netlink.LinkSetNoMaster(link(tapA)))
	expect("dropped by a bridge that stays", one, two, back(one, tapA))

	must(AttachTap(t.Context(), tapA, other))
	expect("moved by hand", other, two)
	del(one)
	bridge(one)
	expect("its old bridge made again", other, two)
	del(other)
	expect("the bridge it was moved to gone", one, two, back(one, tapA))

	must(netlink.LinkSetDown(link(tapA)))
	must(netlink.LinkSetNoMaster(link(tapA)))
	del(one)
	bridge(one)
	expect("set down by hand", "", two)
	if link(tapA).Attrs().Flags&net.FlagUp != 0 {
		t.Error("the tap that was set down is up")
	}
	must(netlink.LinkSetUp(link(tapA)))
	expect("set up again", one, two, back(one, tapA))

	// A bridge made again before the first look at it.
	stop()
	del(two)
	bridge(two)
	stop = keep()
	expect("made again before the first look", one, two, back(two, tapB))

	// As systemd-networkd does to a tap it was not told to leave alone.
	stop()
	addr := func(name string, want int) {
		t.Helper()
		addrs, err := netlink.AddrList(link(name), netlink.FAMILY_V4)
		must(err)
		if len(addrs) != want {
			t.Errorf("%s has %v, want %d of them", name, addrs, want)
		}
	}
	for name, ip := range map[string]string{tapA: "192.168.213.1/28", tapB: "192.168.213.17/28"} {
		a, err := netlink.ParseAddr(ip)
		must(err)
		must(netlink.AddrAdd(link(name), a))
		must(netlink.LinkSetNoMaster(link(name)))
	}
	must(netlink.LinkSetDown(link(tapB)))
	updates, done := make(chan netlink.LinkUpdate, 100), make(chan struct{})
	defer close(done)
	must(netlink.LinkSubscribe(updates, done))
	Repair([]Card{{Tap: tapA, Bridge: one}, {Tap: tapB, Bridge: two}, {Tap: "sp-e2erjx", Bridge: one}}, func(format string, a ...any) { lines <- fmt.Sprintf(format, a...) })
	expect("repaired, but for one that was set down", one, "", back(one, tapA))
	addr(tapA, 0)
	addr(tapB, 1)
	// Until the link goes down, networkd goes on serving DHCP there.
	down := false
	for len(updates) > 0 {
		u := <-updates
		down = down || u.Attrs().Name == tapA && u.Attrs().Flags&net.FlagUp == 0
	}
	if flags := link(tapA).Attrs().Flags; !down || flags&net.FlagUp == 0 {
		t.Errorf("the tap went down: %v; it is now %v", down, flags)
	}
}
