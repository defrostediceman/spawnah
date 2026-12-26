// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"net/netip"
	"slices"

	"github.com/google/nftables"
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

// The rules go by where a connection was opened to, which the kernel keeps with
// it, and by where it goes in the end: the two differ where the host changes the
// destination, for a published port or by another tool's rule. Each packet is
// judged by the rules there are then, so a connection from before them, or from
// while something had removed them, is no way past.
//
// The kernel is not made to forget such a connection. The next packet of its
// other end would open one to the guest, on which the guest could send for good.
// It is stopped both ways instead. A guest can still end one by itself, with a
// reset that only the host sees: so a TCP or SCTP connection to a guest starts
// as one does, or it is none.

// The chains that judge what guests opened: by where to, and with that by where
// a packet of theirs goes, or where one to them comes from.
const (
	askedChain   = "asked"
	outwardChain = "outward"
	inwardChain  = "inward"
)

// rules are the block's chains, and what forward and input have of them, for
// what passes through the host and what is for it. A DNS server is known by
// where a connection was opened to alone: it may be behind a port of the host's.
func (b Block) rules(bridge string, subnet netip.Prefix, dns []netip.Addr) (chains []fwChain, forward, input [][]expr.Any) {
	if b.empty() {
		return nil, nil, nil
	}
	accept, drop := verdict(expr.VerdictAccept, ""), verdict(expr.VerdictDrop, "")
	gateway := subnet.Masked().Addr().Next()
	// What a guest sends back on a connection opened to it passes. An ICMP error
	// counts as sent back on the connection it quotes, and a guest may quote one
	// that was opened to something else, the gateway among them.
	guestAsked := rule(isIPv4(), ct(expr.CtKeySRC, ctReply),
		[]expr.Any{&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: gateway.AsSlice()}}, inPrefix(expr.CmpOpEq, subnet))
	noError := ctBits(expr.CtKeySTATE, expr.CtStateBitRELATED, false)
	outward := [][]expr.Any{
		rule(replying(), guestAsked, accept),
		// From what is behind a guest that is a router.
		rule(replying(), noError, routedBack(), accept),
		rule(replying(), drop),
		verdict(expr.VerdictJump, askedChain),
	}
	inward := [][]expr.Any{verdict(expr.VerdictJump, askedChain)}
	var asked [][]expr.Any
	for _, ip := range dns {
		for _, udp := range []bool{true, false} {
			// An error may be about a question of the host's.
			asked = append(asked, rule(noError, askedDNS(ip, udp), accept))
		}
	}
	for _, p := range b.Nets {
		asked = append(asked, rule(isIPv4(), ct(expr.CtKeyDST, ctOriginal), inPrefix(expr.CmpOpEq, p), drop))
		outward = append(outward, rule(addrIn(destAddr, expr.CmpOpEq, p), drop))
		inward = append(inward, rule(addrIn(sourceAddr, expr.CmpOpEq, p), drop))
	}

	fromGuest := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, bridge)
	leaving := rule(fromGuest, matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge))
	// The answers to what guests opened. An ICMP error is not one: it may be
	// about a connection that is let through, and come from a blocked router.
	toGuest := rule(matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge), replying(), ctBits(expr.CtKeySTATE, expr.CtStateBitESTABLISHED, true))
	arriving := rule(matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge), toGuest)

	forward = [][]expr.Any{rule(leaving, verdict(expr.VerdictJump, outwardChain)), rule(arriving, verdict(expr.VerdictJump, inwardChain))}
	input = [][]expr.Any{rule(fromGuest, verdict(expr.VerdictJump, outwardChain))}
	output := [][]expr.Any{rule(toGuest, verdict(expr.VerdictJump, inwardChain))}
	for _, midway := range [][]expr.Any{noSYN(), noINIT()} {
		opened := rule(matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge), ctBits(expr.CtKeySTATE, expr.CtStateBitNEW, true), midway, drop)
		forward = append(forward, rule(matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge), opened))
		output = append(output, opened)
	}
	if b.Host {
		// DHCP goes on: its server's frames pass by these rules.
		forward = append(forward, rule(leaving, redirected(), drop), rule(arriving, redirected(), drop))
		input = append(input, rule(fromGuest, drop))
		output = append(output, rule(toGuest, drop))
	} else if slices.ContainsFunc(b.Nets, func(p netip.Prefix) bool { return p.Contains(gateway) }) {
		// What is sent to all, the host's programs answer from the gateway.
		for _, kind := range []uint32{unix.RTN_BROADCAST, unix.RTN_MULTICAST} {
			input = append(input, rule(fromGuest, sentTo(kind), drop))
		}
	}
	return []fwChain{
		{name: askedChain, rules: asked}, {name: outwardChain, rules: outward}, {name: inwardChain, rules: inward},
		{name: "answers", hook: *nftables.ChainHookOutput, prio: *nftables.ChainPriorityFilter, typ: nftables.ChainTypeFilter, rules: output},
	}, forward, input
}

func verdict(kind expr.VerdictKind, chain string) []expr.Any {
	return []expr.Any{&expr.Verdict{Kind: kind, Chain: chain}}
}

// noSYN matches TCP packets that do not open a connection. The kernel takes one
// of a connection it does not know for a new one.
func noSYN() []expr.Any {
	const syn = 2
	return rule(l4proto(unix.IPPROTO_TCP), []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 13, Len: 1},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 1, Mask: []byte{syn}, Xor: []byte{0}},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{0}},
	})
}

// noINIT is the same for SCTP, by a packet's first chunk.
func noINIT() []expr.Any {
	const init = 1
	return rule(l4proto(unix.IPPROTO_SCTP), field(expr.PayloadBaseTransportHeader, 12, expr.CmpOpNeq, []byte{init}))
}

// The directions of a connection, IP_CT_DIR_ORIGINAL and IP_CT_DIR_REPLY.
const (
	ctOriginal = 0
	ctReply    = 1
)

// replying matches what the end a connection was opened to sends.
func replying() []expr.Any {
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeyDIRECTION},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{ctReply}},
	}
}

// routedBack matches packets that came by where the host sends to their source.
func routedBack() []expr.Any {
	return []expr.Any{
		&expr.Fib{Register: 1, FlagSADDR: true, FlagIIF: true, ResultOIF: true},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: []byte{0, 0, 0, 0}},
	}
}

// ct loads what the packets of a connection have in one direction, whichever way
// this one goes. The kernel reads the first byte of the four the library writes.
func ct(key expr.CtKey, direction uint32) []expr.Any {
	return []expr.Any{&expr.Ct{Register: 1, Key: key, Direction: direction << 24}}
}

// askedDNS matches connections that were opened to port 53 of an address.
func askedDNS(ip netip.Addr, udp bool) []expr.Any {
	is := func(value []byte) []expr.Any {
		return []expr.Any{&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: value}}
	}
	return rule(isIPv4(), ct(expr.CtKeyPROTOCOL, ctOriginal), is([]byte{ipProto(udp)}),
		ct(expr.CtKeyDST, ctOriginal), is(ip.AsSlice()), ct(expr.CtKeyPROTODST, ctOriginal), is(portBytes(53)))
}

// redirected matches connections whose destination the host has changed: what
// they asked for was the host's to answer.
func redirected() []expr.Any { return ctBits(expr.CtKeySTATUS, ctStatusDNAT, true) }

func isIPv4() []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
	}
}
