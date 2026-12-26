// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// flow is a connection the kernel keeps track of: who opened it and to what
// address, and which one answers, where the host changed it.
type flow struct {
	*netlink.ConntrackFlow
	from, asked, got netip.Addr
}

type flowFilter func(flow) bool

func (pick flowFilter) MatchConntrackFlow(f *netlink.ConntrackFlow) bool {
	var addrs [3]netip.Addr
	for i, ip := range []net.IP{f.Forward.SrcIP, f.Forward.DstIP, f.Reverse.SrcIP} {
		addrs[i], _ = netip.AddrFromSlice(ip.To4())
	}
	return pick(flow{f, addrs[0], addrs[1], addrs[2]})
}

// forget has the kernel forget the IPv4 connections picked. The next packet of
// one, from either end, is a new connection, and goes by the rules there are
// then.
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
	own, held, err := hostAddrs()
	if err == nil {
		err = forget(func(f flow) bool { return fw.stale(f, own, append(held, fw.subnet)) })
	}
	if err != nil {
		return fmt.Errorf("what was already sent to the UDP ports network %s publishes may not reach its guests until the sender pauses: %w", fw.bridge, err)
	}
	return nil
}

// stale reports whether the rules would send the flow to a guest it does not go
// to, as they stand in dnat: own are the host's addresses they are for. A flow
// by a port that is no longer published is not stale: like a TCP connection, it
// goes on until it ends.
//
// One from a guest, on any of the networks in held, is not looked at. The rules
// leave those on the network's own to the host. Another network may block the
// flow: were it forgotten, the next packet from the end that had the port would
// open one to the guest.
func (fw firewall) stale(f flow, own []netip.Addr, held []netip.Prefix) bool {
	if f.Forward.Protocol != unix.IPPROTO_UDP || !slices.Contains(own, f.asked) || !slices.Contains(own, f.from) &&
		slices.ContainsFunc(held, func(p netip.Prefix) bool { return p.Contains(f.from) }) {
		return false
	}
	i := slices.IndexFunc(fw.forwards, func(p Forward) bool {
		return p.UDP && p.HostPort == f.Forward.DstPort && (!p.Host.IsValid() || p.Host == f.asked)
	})
	return i >= 0 && (f.got != fw.forwards[i].Guest || f.Reverse.SrcPort != fw.forwards[i].GuestPort)
}

// hostAddrs are the host's IPv4 addresses, but for the loopback ones, which no
// port is published on. held are the subnets of the networks of spawnah's that
// block something, which have an input chain in every version, and of those with
// no rules there to tell.
func hostAddrs() (own []netip.Addr, held []netip.Prefix, err error) {
	c, err := nftables.New()
	if err != nil {
		return nil, nil, err
	}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return nil, nil, err
	}
	has := func(bridge, chain string) bool {
		return slices.ContainsFunc(chains, func(ch *nftables.Chain) bool { return ch.Table.Name == tableName(bridge) && ch.Name == chain })
	}
	links, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}
	for _, link := range links {
		addrs, err := link.Addrs()
		if err != nil {
			return nil, nil, err
		}
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err != nil || !p.Addr().Is4() || p.Addr().IsLoopback() {
				continue
			}
			own = append(own, p.Addr())
			// The name is as resource.BridgeName makes it.
			if strings.HasPrefix(link.Name, "sp-") && (has(link.Name, "input") || !has(link.Name, "forward")) {
				held = append(held, p.Masked())
			}
		}
	}
	return own, held, nil
}
