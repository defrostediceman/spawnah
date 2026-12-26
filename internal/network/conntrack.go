// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// flow is a connection the kernel keeps track of: who opened it and to what
// address, and which one answers, and to whom, where the host changed them.
type flow struct {
	*netlink.ConntrackFlow
	from, asked, got, back netip.Addr
}

type flowFilter func(flow) bool

func (pick flowFilter) MatchConntrackFlow(f *netlink.ConntrackFlow) bool {
	var addrs [4]netip.Addr
	for i, ip := range []net.IP{f.Forward.SrcIP, f.Forward.DstIP, f.Reverse.SrcIP, f.Reverse.DstIP} {
		addrs[i], _ = netip.AddrFromSlice(ip.To4())
	}
	return pick(flow{f, addrs[0], addrs[1], addrs[2], addrs[3]})
}

// forget has the kernel forget the IPv4 connections picked. The next packet of
// one is a new connection, and goes by the rules there are then.
func forget(pick flowFilter) error {
	_, err := netlink.ConntrackDeleteFilters(netlink.ConntrackTable, unix.AF_INET, pick)
	return err
}

// cutStale has the kernel forget the UDP flows to the ports published that go
// elsewhere than to the guest. Only a flow's first packet is looked up in the
// rules, and one whose sender does not pause never ends by itself.
func cutStale(fw firewall) error {
	if !slices.ContainsFunc(fw.forwards, func(p Forward) bool { return p.UDP }) {
		return nil
	}
	own, err := hostAddrs()
	if err == nil {
		err = forget(func(f flow) bool { return fw.stale(f, own) })
	}
	if err != nil {
		return fmt.Errorf("what was already sent to the UDP ports network %s publishes may not reach its guests until the sender pauses: %w", fw.bridge, err)
	}
	return nil
}

// stale reports whether the rules would send the flow to a guest it does not go
// to, as they stand in dnat: own are the host's addresses they are for, and the
// guests' own bridge is left out. A flow by a port that is no longer published
// is not stale: like a TCP connection, it goes on until it ends.
func (fw firewall) stale(f flow, own []netip.Addr) bool {
	if f.Forward.Protocol != unix.IPPROTO_UDP || !slices.Contains(own, f.asked) ||
		fw.subnet.Contains(f.from) && !slices.Contains(own, f.from) {
		return false
	}
	i := slices.IndexFunc(fw.forwards, func(p Forward) bool {
		return p.UDP && p.HostPort == f.Forward.DstPort && (!p.Host.IsValid() || p.Host == f.asked)
	})
	return i >= 0 && (f.got != fw.forwards[i].Guest || f.Reverse.SrcPort != fw.forwards[i].GuestPort)
}

// hostAddrs are the host's IPv4 addresses, but for the loopback ones, which no
// port is published on.
func hostAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			ip, _ := netip.AddrFromSlice(n.IP.To4())
			out = append(out, ip)
		}
	}
	return out, nil
}
