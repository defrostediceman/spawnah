// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package network runs one virtual network: a bridge, its firewall rules and
// a DHCP server, with nothing needed from the host but the kernel. It talks
// netlink and nftables directly and serves DHCP itself.
package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
)

type Config struct {
	Bridge string
	Subnet netip.Prefix
	// Mode is what the guests reach beyond the network.
	Mode Mode
	// LeaseFile is where DHCP leases are kept.
	LeaseFile string
	// Reserved returns the addresses kept for particular clients, by MAC.
	// It is asked again from time to time, so it may change while serving.
	// When it fails, the last list it gave stays in force.
	Reserved func() (map[string]netip.Addr, error)
	// Guests returns the VMs on the network. With it, each VM's port is
	// held to the VM's own MAC and address; without it nothing is, as for a
	// network whose ports are not VMs' taps. It is asked once a second.
	Guests func() ([]Guest, error)
	// IsolateGuests keeps the VMs on the network from reaching each other.
	// It needs Guests.
	IsolateGuests bool
	Logf          func(format string, args ...any)
}

// Mode is what a network's guests reach beyond it, and what reaches them.
type Mode int

const (
	// Isolated guests reach each other and nothing else.
	Isolated Mode = iota
	// NAT guests reach the outside through the host, as the host: the
	// outside sees the host's address and cannot open a connection to them.
	NAT
	// Routed guests reach the outside through the host with their own
	// addresses, and the outside reaches them: whatever is to answer them
	// needs a route to the network by way of the host.
	Routed
)

func (m Mode) String() string {
	return map[Mode]string{Isolated: "isolated", NAT: "nat", Routed: "routed"}[m]
}

func (c Config) validate() error {
	if c.Bridge == "" {
		return errors.New("no bridge name")
	}
	if !c.Subnet.IsValid() || !c.Subnet.Addr().Is4() || c.Subnet != c.Subnet.Masked() {
		return fmt.Errorf("subnet %s is not an IPv4 network address", c.Subnet)
	}
	return nil
}

// Run brings the network up, tells systemd it is ready, serves DHCP until ctx
// is cancelled, then takes the network down again.
func Run(ctx context.Context, c Config) error {
	if err := c.validate(); err != nil {
		return err
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	pool, err := NewPool(c.Subnet, c.LeaseFile, c.Logf)
	if err != nil {
		return err
	}
	pool.reserved = c.Reserved

	if err := subnetFree(c.Bridge, c.Subnet); err != nil {
		return err
	}
	if err := ensureBridge(c.Bridge, pool.Gateway(), c.Subnet.Bits()); err != nil {
		return err
	}
	if c.Mode != Isolated {
		if err := enableForwarding(); err != nil {
			return fmt.Errorf("enabling IPv4 forwarding: %w", err)
		}
	}
	if err := applyFirewall(c.Bridge, c.Subnet, c.Mode, c.IsolateGuests); err != nil {
		return err
	}
	g := &guard{bridge: c.Bridge, pool: pool, guests: c.Guests, apart: c.IsolateGuests, logf: c.Logf}
	g.refresh()
	g.sync(true)
	// The guard is a protection a network may have to do without, on a
	// kernel that cannot take its rules. Keeping guests apart is something
	// the spec asked for by name: a network that cannot do it does not come
	// up as if it had.
	if c.IsolateGuests && !g.working() {
		return fmt.Errorf("network %s: the rules that keep its guests apart could not be installed", c.Bridge)
	}
	dhcp := newDHCPServer(pool, c.Mode != Isolated, c.Logf)
	dhcp.granted = func() { g.sync(false) }
	srv, stopped, err := dhcp.serve(c.Bridge)
	if err != nil {
		return fmt.Errorf("dhcp on %s: %w", c.Bridge, err)
	}
	defer srv.Close()

	c.Logf("network %s up: %s, gateway %s, %s", c.Bridge, c.Subnet, pool.Gateway(), c.Mode)
	if err := notifyReady(); err != nil {
		c.Logf("sd_notify: %v", err)
	}

	// Stopped before the rules are taken down, or it would put them back.
	watch, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		keepFirewall(watch, c.Bridge, c.Subnet, c.Mode, c.IsolateGuests, c.Logf, func() { g.refresh(); g.sync(true) })
	}()
	stopWatch := func() { close(watch); <-watched }

	select {
	case <-ctx.Done():
		stopWatch()
		_ = srv.Close()
		return Down(c.Bridge)
	case err := <-stopped:
		// The bridge and rules are left for the restarted daemon to adopt,
		// so running VMs stay connected.
		stopWatch()
		return fmt.Errorf("dhcp on %s stopped: %w", c.Bridge, err)
	}
}

// Down removes a network's firewall rules and bridge. It is safe to call for
// a network that is already gone.
func Down(bridge string) error {
	return errors.Join(removeFirewall(bridge), removeGuard(bridge), deleteBridge(bridge))
}

// notifyReady tells systemd a Type=notify service has finished starting. It
// does nothing when not run by systemd.
func notifyReady() error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	if path[0] == '@' {
		path = "\x00" + path[1:] // abstract socket
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte("READY=1"))
	return err
}
