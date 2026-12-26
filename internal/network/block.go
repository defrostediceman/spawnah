// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"net/netip"
	"slices"

	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// Block is what the guests of a network may open no connection to.
type Block struct {
	// Host is the host itself, at any address, and what it sends on
	// elsewhere, as it does a published port.
	Host bool
	Nets []netip.Prefix
}

func (b Block) empty() bool { return !b.Host && len(b.Nets) == 0 }

// A destination can be changed on its way through the host, by a published port
// or another tool's rule. So what a connection was opened to is noted on it
// before that, as conntrack labels: bits which nothing else on a host commonly
// uses, and which are set without touching the others.
var (
	labelDNS     = [16]byte{15: 0x80}
	labelBlocked = [16]byte{15: 0x40}
)

// rules are those for what the guests open connections to: opened notes it,
// and forward and input, for what leaves the bridge and what is for the host,
// decide by that and by where the connection goes in the end. A DNS server is
// known by the first alone, as one may be behind a port of the host's.
//
// opened drops nothing: on a host with br_netfilter it sees what guests on
// the bridge send each other, which is not for these rules to stop.
func (b Block) rules(bridge string, dns []netip.Addr) (opened, forward, input [][]expr.Any) {
	if b.empty() {
		return nil, nil, nil
	}
	fromBridge := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, bridge)
	leaving := rule(fromBridge, matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge))
	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	accept := []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}}
	for _, pass := range [][]expr.Any{answers(), labelled(labelDNS)} {
		forward = append(forward, rule(leaving, pass, accept))
		input = append(input, rule(fromBridge, pass, accept))
	}
	refuse := func(match []expr.Any) {
		forward = append(forward, rule(leaving, match, drop))
		if !b.Host {
			input = append(input, rule(fromBridge, match, drop))
		}
	}
	for _, ip := range dns {
		for _, udp := range []bool{true, false} {
			opened = append(opened, rule(fromBridge, to(ip, 53, udp), setLabel(labelDNS)))
		}
	}
	if b.Host {
		// DHCP goes on: its server sees frames before these rules.
		input = append(input, rule(fromBridge, drop))
		forward = append(forward, rule(leaving, redirected(), drop))
	}
	if len(b.Nets) > 0 {
		refuse(labelled(labelBlocked))
	}
	for _, p := range b.Nets {
		opened = append(opened, rule(fromBridge, addrIn(destAddr, expr.CmpOpEq, p), setLabel(labelBlocked)))
		refuse(addrIn(destAddr, expr.CmpOpEq, p))
	}
	return opened, forward, input
}

// answers matches what a guest sends back on a connection opened to it. What it
// sends on one of its own goes through the rules each time, so that one made
// before them is no way past.
func answers() []expr.Any {
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeyDIRECTION},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{ctReply}},
	}
}

// ctReply is IP_CT_DIR_REPLY.
const ctReply = 1

// cutBlocked has the kernel forget the connections guests opened, before the
// rules were there, that the rules cannot judge or would stop one way only.
func cutBlocked(fw firewall) error {
	if fw.block.empty() {
		return nil
	}
	if err := forget(fw.cuts); err != nil {
		return fmt.Errorf("connections the guests of network %s had to what it now blocks: %w", fw.bridge, err)
	}
	return nil
}

// cuts picks, of those guests opened:
//   - one to a DNS server that is not labelled as such. A connection has room
//     for labels only if there were rules for them when it was made, and
//     without one the rules would stop it. The guest's next packet makes
//     another.
//   - one labelled for what no longer holds: a DNS server that is none any
//     more, or a network that is not blocked now. The rules go by the label.
//   - a blocked one with an address the host changes. Where it was opened to is
//     in the label too, and the other end, which knows only the host's address,
//     could send on for as long as it likes.
//
// Any other blocked one is left, and what the guest sends on it is dropped. Were
// it forgotten, the next packet from the other end, the host or one that a
// routed network lets in, would be a connection opened to the guest. So would
// the guest's own next one be, on a connection the host opened from the address
// it has on the network: those are not looked at.
func (fw firewall) cuts(f flow) bool {
	if !fw.subnet.Contains(f.from) || f.from == fw.subnet.Masked().Addr().Next() {
		return false
	}
	blocked := slices.ContainsFunc(fw.block.Nets, func(p netip.Prefix) bool {
		return p.Contains(f.asked) || p.Contains(f.got)
	})
	switch isDNS := f.Forward.DstPort == 53 && slices.Contains(fw.dns, f.asked); {
	case isDNS != f.has(labelDNS):
		return true
	case isDNS:
		return false
	case f.has(labelBlocked) && !blocked:
		return true
	case f.asked == f.got && f.from == f.back:
		return false
	}
	return fw.block.Host && f.asked != f.got || blocked
}

// has is whether the connection has one of the labels above.
func (f flow) has(label [16]byte) bool {
	return len(f.Labels) == len(label) && f.Labels[15]&label[15] != 0
}

func setLabel(label [16]byte) []expr.Any {
	return []expr.Any{
		&expr.Immediate{Register: 1, Data: label[:]},
		&expr.Ct{Register: 1, SourceRegister: true, Key: expr.CtKeyLABELS},
	}
}

func labelled(label [16]byte) []expr.Any {
	none := make([]byte, len(label))
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeyLABELS},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: uint32(len(label)), Mask: label[:], Xor: none},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: none},
	}
}

// redirected matches connections whose destination the host has changed: what
// they asked for was the host's to answer.
func redirected() []expr.Any {
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATUS},
		&expr.Bitwise{
			SourceRegister: 1, DestRegister: 1, Len: 4,
			Mask: binaryutil.NativeEndian.PutUint32(ctStatusDNAT), Xor: []byte{0, 0, 0, 0},
		},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: []byte{0, 0, 0, 0}},
	}
}

func isIPv4() []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
	}
}
