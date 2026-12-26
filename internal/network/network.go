// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package network runs one virtual network: a bridge, its firewall rules and
// a DHCP server, with nothing needed from the host but the kernel.
package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
)

type Config struct {
	Bridge string
	// Owner labels the bridge, as resource.BridgeOwner makes it.
	Owner  string
	Subnet netip.Prefix
	// Mode is what the guests reach beyond the network.
	Mode Mode
	// LeaseFile is where DHCP leases are kept.
	LeaseFile string
	// Reserved returns the addresses kept for particular clients, by MAC.
	Reserved func() (map[string]netip.Addr, error)
	// Guests returns the VMs on the network, with the ports published for
	// them.
	Guests func() ([]Guest, error)
	// IsolateGuests keeps the VMs on the network from reaching each other.
	IsolateGuests bool
	// Block is what the guests of a NAT or routed network may open no
	// connection to. The DNS servers DHCP gives them stay reachable.
	Block Block
	// NoDefaultRoute leaves the router out of DHCP offers.
	NoDefaultRoute bool
	Logf           func(format string, args ...any)
}

// Mode is what a network's guests reach beyond it, and what reaches them.
type Mode int

const (
	// Isolated guests reach each other and nothing else.
	Isolated Mode = iota
	// NAT guests reach the outside through the host, as the host: the
	// outside sees the host's address and cannot open a connection to them
	// but by a published port.
	NAT
	// Routed guests reach the outside with their own addresses, and are
	// reachable from it.
	Routed
	// Switch is a bridge and nothing else: no host address, DHCP or guard, so
	// guests may use any addresses, and reach only each other.
	Switch
)

func (m Mode) String() string {
	return map[Mode]string{Isolated: "isolated", NAT: "nat", Routed: "routed", Switch: "switch"}[m]
}

func (c Config) validate() error {
	if c.Bridge == "" {
		return errors.New("no bridge name")
	}
	if !c.Block.empty() && c.Mode != NAT && c.Mode != Routed {
		return fmt.Errorf("a network that is %s has nothing to block", c.Mode)
	}
	if c.Mode == Switch {
		if c.Subnet.IsValid() || c.IsolateGuests {
			return errors.New("a switch has no subnet and no guard to keep guests apart")
		}
		return nil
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
	if c.Mode == Switch {
		return runSwitch(ctx, c)
	}
	pool, err := NewPool(c.Subnet, c.LeaseFile, c.Logf)
	if err != nil {
		return err
	}
	pool.reserved = c.Reserved

	if err := subnetFree(c.Bridge, c.Subnet); err != nil {
		return err
	}
	if err := ensureBridge(c.Bridge, c.Owner, netip.PrefixFrom(pool.Gateway(), c.Subnet.Bits())); err != nil {
		return err
	}
	if c.Mode != Isolated {
		if err := enableForwarding(c.Bridge); err != nil {
			return fmt.Errorf("enabling IPv4 forwarding: %w", err)
		}
	}
	g := &guard{bridge: c.Bridge, pool: pool, guests: c.Guests, apart: c.IsolateGuests, logf: c.Logf}
	g.refresh()
	published := func() []Forward {
		if c.Mode != NAT {
			return nil
		}
		// A guest whose address is not yet one of a subnet that has changed
		// is not published until it is.
		return slices.DeleteFunc(g.forwards(), func(f Forward) bool { return !c.Subnet.Contains(f.Guest) })
	}
	dhcp := newDHCPServer(pool, c.Mode != Isolated, !c.NoDefaultRoute, c.Logf)
	rules := func() firewall {
		fw := firewall{bridge: c.Bridge, subnet: c.Subnet, mode: c.Mode, apart: c.IsolateGuests, forwards: published(), block: c.Block}
		if !c.Block.empty() {
			fw.dns = dhcp.given()
		}
		return fw
	}
	// A kernel that cannot publish the ports is asked again every second.
	installed, refused, err := installFirewall(rules())
	if err != nil {
		return err
	}
	if refused != nil {
		c.Logf("network %s: its guests' ports are not published: %v", c.Bridge, refused)
	}
	if err := cutStale(installed); err != nil {
		c.Logf("%v", err)
	}
	// What guests send is blocked whether or not this can be done.
	if err := cutBlocked(installed); err != nil {
		c.Logf("%v", err)
	}
	g.sync(true)
	// The guard is a protection a network may have to do without, on a
	// kernel that cannot take its rules.
	if c.IsolateGuests && !g.working() {
		return fmt.Errorf("network %s: the rules that keep its guests apart could not be installed", c.Bridge)
	}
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
		keepFirewall(watch, installed, c.Logf, func() firewall {
			g.refresh()
			g.sync(true)
			return rules()
		})
	}()
	zoned := make(chan struct{})
	go func() {
		defer close(zoned)
		if c.Mode != Isolated {
			keepZone(watch, c.Bridge, c.Logf)
		}
	}()
	stopWatch := func() { close(watch); <-watched; <-zoned }

	select {
	case <-ctx.Done():
		stopWatch()
		_ = srv.Close()
		// A daemon of an older unit, with no owner, took only a bridge with
		// no label: one labelled since is not its own.
		return down(c.Bridge, c.Owner, false)
	case err := <-stopped:
		// The bridge and rules are left for the restarted daemon to adopt,
		// so running VMs stay connected.
		stopWatch()
		return fmt.Errorf("dhcp on %s stopped: %w", c.Bridge, err)
	}
}

func runSwitch(ctx context.Context, c Config) error {
	if err := ensureBridge(c.Bridge, c.Owner, netip.Prefix{}); err != nil {
		return err
	}
	// What a network of another mode left, on a bridge adopted after it
	// exited without taking it down.
	if err := errors.Join(removeGuard(c.Bridge), releaseForwarding(c.Bridge)); err != nil {
		return err
	}
	rules := firewall{bridge: c.Bridge, mode: Switch}
	if err := applyFirewall(rules); err != nil {
		return err
	}
	c.Logf("network %s up: a switch, with no address of the host's", c.Bridge)
	if err := notifyReady(); err != nil {
		c.Logf("sd_notify: %v", err)
	}
	watch, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		keepFirewall(watch, rules, c.Logf, func() firewall { return rules })
	}()
	<-ctx.Done()
	close(watch)
	<-watched
	return down(c.Bridge, c.Owner, false)
}

// Down removes a network's firewall rules and bridge.
// A bridge labelled another's is left alone, rules and all: its name clashes
// with this network's, and it is that network's. With owner "", any is
// taken down.
func Down(bridge, owner string) error {
	return down(bridge, owner, owner == "")
}

// down takes the network down unless its bridge is labelled another's; with
// owner "", any label is another's unless anyLabel. Under the bridge's lock,
// so that it does not find unlabelled a bridge another daemon is labelling.
func down(bridge, owner string, anyLabel bool) error {
	unlock, err := lockBridge(bridge)
	if err != nil {
		return err
	}
	defer unlock()
	got, err := BridgeOwner(bridge)
	if err != nil {
		return err
	}
	if got != "" && got != owner && !anyLabel {
		return nil
	}
	return errors.Join(unbindZone(bridge), removeFirewall(bridge), removeGuard(bridge), deleteBridge(bridge), releaseForwarding(bridge))
}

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
