// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// The words block takes beside networks.
const (
	// BlockHost is every address of the host's.
	BlockHost = "host"
	// BlockPrivate is the networks of privateNets.
	BlockPrivate = "private"
)

// MaxBlock bounds the rules a network has: each is looked at every second. A
// network is tested with this many beside MaxPorts.
const MaxBlock = 64

// privateNets are the addresses that are not the internet's: private ones,
// those of carrier-grade NAT, which overlay networks use too, and link-local
// ones, a cloud's metadata server among them.
var privateNets = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// ParseBlock reads what block names: whether the host is among it, and the
// networks, without those that are part of another.
func ParseBlock(entries []string) (host bool, nets []netip.Prefix, err error) {
	if len(entries) > MaxBlock {
		return false, nil, fmt.Errorf("%d entries; at most %d", len(entries), MaxBlock)
	}
	var all []netip.Prefix
	for _, s := range entries {
		switch s {
		case BlockHost:
			host = true
			continue
		case BlockPrivate:
			all = append(all, privateNets...)
			continue
		}
		p, err := blockNet(s)
		if err != nil {
			return false, nil, err
		}
		all = append(all, p)
	}
	// The wider first, so that what is part of another comes after it.
	slices.SortFunc(all, func(a, b netip.Prefix) int {
		if a.Bits() != b.Bits() {
			return a.Bits() - b.Bits()
		}
		return a.Addr().Compare(b.Addr())
	})
	for _, p := range all {
		if !slices.ContainsFunc(nets, p.Overlaps) {
			nets = append(nets, p)
		}
	}
	return host, nets, nil
}

func blockNet(s string) (netip.Prefix, error) {
	if ip, err := netip.ParseAddr(s); err == nil && ip.Is4() {
		return netip.Prefix{}, fmt.Errorf("%q: want a network; one address is %s/32", s, s)
	}
	p, err := netip.ParsePrefix(s)
	switch {
	case strings.Contains(s, ":"):
		return p, fmt.Errorf("%q: only IPv4 is supported", s)
	case err != nil:
		return p, fmt.Errorf("%q: want an IPv4 network, such as 192.0.2.0/24, %q or %q", s, BlockPrivate, BlockHost)
	case p != p.Masked():
		return p, fmt.Errorf("%q: host bits set; the network address is %s", s, p.Masked())
	case p.Addr().IsLoopback():
		return p, fmt.Errorf("%q: no guest reaches the host by its loopback addresses; %q is all of its others", s, BlockHost)
	}
	return p, nil
}

// checkBlock writes a network's block in order, as its order means nothing.
func (n *Network) checkBlock() error {
	if len(n.Block) == 0 {
		n.Block = nil
		return nil
	}
	switch n.Mode {
	case ModeIsolated:
		return errors.New("block: an isolated network's guests reach nothing beyond it already")
	case ModeSwitch:
		return errors.New("block: a switch's guests reach nothing beyond it already")
	}
	if _, _, err := ParseBlock(n.Block); err != nil {
		return fmt.Errorf("block: %w", err)
	}
	n.Block = slices.Clone(n.Block)
	slices.Sort(n.Block)
	n.Block = slices.Compact(n.Block)
	return nil
}
