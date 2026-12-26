// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// Forward is a port of the host's whose connections go to a guest on a NAT
// network.
type Forward struct {
	// Host is the address of the host's it is on; unset for all of them.
	Host      netip.Addr
	HostPort  uint16
	UDP       bool
	Guest     netip.Addr
	GuestPort uint16
}

func (f Forward) String() string {
	proto, host := "tcp", "*"
	if f.UDP {
		proto = "udp"
	}
	if f.Host.IsValid() {
		host = f.Host.String()
	}
	return fmt.Sprintf("%s:%d/%s to %s:%d", host, f.HostPort, proto, f.Guest, f.GuestPort)
}

func describeForwards(list []Forward) string {
	if len(list) == 0 {
		return "none"
	}
	var out []string
	for _, f := range list {
		out = append(out, f.String())
	}
	return strings.Join(out, ", ")
}

// forwards are the ports of the guests last listed, in a fixed order.
func (g *guard) forwards() []Forward {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []Forward
	for _, guest := range g.last {
		out = append(out, guest.Forwards...)
	}
	slices.SortFunc(out, func(a, b Forward) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(out)
}

const (
	// ctStatusDNAT is IPS_DST_NAT: the connection's destination was changed.
	ctStatusDNAT = 1 << 5
	addrLocal    = unix.RTN_LOCAL
)

func field(base expr.PayloadBase, offset uint32, op expr.CmpOp, value []byte) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: base, Offset: offset, Len: uint32(len(value))}, //nolint:gosec // a port or an address
		&expr.Cmp{Op: op, Register: 1, Data: value},
	}
}

func portBytes(p uint16) []byte { return binary.BigEndian.AppendUint16(nil, p) }

// to matches IPv4 packets to a port of an address, any if ip is unset.
func to(ip netip.Addr, port uint16, udp bool) []expr.Any {
	proto := byte(unix.IPPROTO_TCP)
	if udp {
		proto = unix.IPPROTO_UDP
	}
	out := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
	}
	if ip.IsValid() {
		out = append(out, field(expr.PayloadBaseNetworkHeader, 16, expr.CmpOpEq, ip.AsSlice())...)
	}
	out = append(out, &expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}})
	return append(out, field(expr.PayloadBaseTransportHeader, 2, expr.CmpOpEq, portBytes(port))...)
}

// dnat are the rules that send connections to a port of the host's to the
// guest: those from elsewhere, and those the host makes itself, but not to
// its loopback addresses, whose replies the guest could not send back. Those
// from the guests' own bridge are left to the host: the guest would answer
// the other directly, from an address it did not ask.
func (f Forward) dnat(bridge string) (prerouting, output []expr.Any) {
	local := []expr.Any{
		&expr.Fib{Register: 1, FlagDADDR: true, ResultADDRTYPE: true},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(addrLocal)},
	}
	notLoopback := field(expr.PayloadBaseNetworkHeader, 16, expr.CmpOpNeq, []byte{127})
	send := []expr.Any{
		&expr.Immediate{Register: 1, Data: f.Guest.AsSlice()},
		&expr.Immediate{Register: 2, Data: portBytes(f.GuestPort)},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
	}
	match := to(f.Host, f.HostPort, f.UDP)
	return rule(matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge), match, local, send),
		rule(match, notLoopback, local, send)
}

// accept lets in what dnat sent to the guest's port, and to no other of its.
func (f Forward) accept(bridge string) []expr.Any {
	return rule(
		matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge), matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge),
		[]expr.Any{
			&expr.Ct{Register: 1, Key: expr.CtKeySTATUS},
			&expr.Bitwise{
				SourceRegister: 1, DestRegister: 1, Len: 4,
				Mask: binaryutil.NativeEndian.PutUint32(ctStatusDNAT), Xor: []byte{0, 0, 0, 0},
			},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: []byte{0, 0, 0, 0}},
		},
		to(f.Guest, f.GuestPort, f.UDP), []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}})
}

// forwardChains send the ports to the guests, before the host looks at where
// a packet goes. A network with none has no such chain.
func forwardChains(bridge string, forwards []Forward) []fwChain {
	if len(forwards) == 0 {
		return nil
	}
	var pre, out [][]expr.Any
	for _, f := range forwards {
		p, o := f.dnat(bridge)
		pre, out = append(pre, p), append(out, o)
	}
	nat := nftables.ChainTypeNAT
	return []fwChain{
		{name: "prerouting", hook: *nftables.ChainHookPrerouting, prio: *nftables.ChainPriorityNATDest, typ: nat, rules: pre},
		{name: "output", hook: *nftables.ChainHookOutput, prio: *nftables.ChainPriorityNATDest, typ: nat, rules: out},
	}
}

// AwaitForwards waits until the network's daemon has made the rules for the
// ports, and returns those it has not when ctx ends.
func AwaitForwards(ctx context.Context, bridge string, want []Forward) ([]Forward, error) {
	for {
		missing, err := missingForwards(bridge, want)
		if err != nil || len(missing) == 0 {
			return missing, err
		}
		select {
		case <-ctx.Done():
			return missing, nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func missingForwards(bridge string, want []Forward) ([]Forward, error) {
	c, err := nftables.New()
	if err != nil {
		return nil, err
	}
	rules, err := c.GetRules(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)}, &nftables.Chain{Name: "prerouting"})
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, err
	}
	var missing []Forward
	for _, f := range want {
		pre, _ := f.dnat(bridge)
		if !slices.ContainsFunc(rules, func(r *nftables.Rule) bool { return exprText(r.Exprs) == exprText(pre) }) {
			missing = append(missing, f)
		}
	}
	return missing, nil
}
