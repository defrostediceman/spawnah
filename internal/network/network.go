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
	// NAT gives guests a route out through the host; without it the network
	// is isolated.
	NAT bool
	// LeaseFile is where DHCP leases are kept.
	LeaseFile string
	Logf      func(format string, args ...any)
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
	pool, err := NewPool(c.Subnet, c.LeaseFile)
	if err != nil {
		return err
	}

	if err := ensureBridge(c.Bridge, pool.Gateway(), c.Subnet.Bits()); err != nil {
		return err
	}
	if c.NAT {
		if err := enableForwarding(); err != nil {
			return fmt.Errorf("enabling IPv4 forwarding: %w", err)
		}
	}
	if err := applyFirewall(c.Bridge, c.Subnet, c.NAT); err != nil {
		return err
	}
	fw, err := connectFirewalld()
	if err != nil {
		return err
	}
	defer fw.close()
	if err := fw.trust(c.Bridge); err != nil {
		return err
	}
	changes, err := fw.changes()
	if err != nil {
		return err
	}

	srv, err := newDHCPServer(pool, c.NAT, c.Logf).serve(c.Bridge)
	if err != nil {
		return fmt.Errorf("dhcp on %s: %w", c.Bridge, err)
	}
	defer srv.Close()

	c.Logf("network %s up: %s, gateway %s, nat %v", c.Bridge, c.Subnet, pool.Gateway(), c.NAT)
	if err := notifyReady(); err != nil {
		c.Logf("sd_notify: %v", err)
	}

	for {
		select {
		case <-ctx.Done():
			_ = srv.Close()
			fw.untrust(c.Bridge)
			return Down(c.Bridge)
		case <-changes:
			if err := fw.trust(c.Bridge); err != nil {
				c.Logf("%v", err)
			}
		}
	}
}

// Down removes a network's firewall rules and bridge. It is safe to call for
// a network that is already gone.
func Down(bridge string) error {
	fw, _ := connectFirewalld()
	fw.untrust(bridge)
	fw.close()
	return errors.Join(removeFirewall(bridge), deleteBridge(bridge))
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
