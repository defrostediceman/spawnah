// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// Each network owns one nftables table, so its rules can be replaced or
// removed as a unit without touching anyone else's, as podman's netavark does.
// A host firewall keeps its rules in tables of its own and a packet must pass
// them all, so nothing here can open what the host firewall closes.

func tableName(bridge string) string {
	return "spawnah_" + strings.ReplaceAll(bridge, "-", "_")
}

func ifname(name string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return b
}

func matchIf(key expr.MetaKey, op expr.CmpOp, name string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: op, Register: 1, Data: ifname(name)},
	}
}

// established matches packets of connections conntrack already knows (want
// true) or does not (want false).
func established(want bool) []expr.Any {
	op := expr.CmpOpEq
	if want {
		op = expr.CmpOpNeq
	}
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
		&expr.Bitwise{
			SourceRegister: 1, DestRegister: 1, Len: 4,
			Mask: binaryutil.NativeEndian.PutUint32(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED),
			Xor:  []byte{0, 0, 0, 0},
		},
		&expr.Cmp{Op: op, Register: 1, Data: []byte{0, 0, 0, 0}},
	}
}

// sourceIn matches IPv4 packets whose source address is (op equal) or is not
// (op not equal) in subnet.
func sourceIn(op expr.CmpOp, subnet netip.Prefix) []expr.Any {
	network := subnet.Masked().Addr().As4()
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: net.CIDRMask(subnet.Bits(), 32), Xor: []byte{0, 0, 0, 0}},
		&expr.Cmp{Op: op, Register: 1, Data: network[:]},
	}
}

func rule(parts ...[]expr.Any) []expr.Any {
	var out []expr.Any
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// applyFirewall installs the network's rules, replacing any it had.
//
// nat:
//   - masquerade what leaves the subnet by any other interface
//   - drop what leaves the bridge with a source address outside the subnet
//   - drop what is forwarded to the bridge from elsewhere, unless it answers
//     a connection a guest opened
//
// isolated:
//   - drop everything forwarded between the bridge and anything else
//   - drop what guests send to the host itself, unless it answers a
//     connection the host opened
//
// DHCP is unaffected by any of it: the server reads frames from a packet
// socket, before these rules are consulted.
func applyFirewall(bridge string, subnet netip.Prefix, nat bool) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)})
	c.FlushTable(t)

	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	accept := []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}}
	fromBridge := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, bridge)
	toBridge := matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge)
	notFromBridge := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge)
	notToBridge := matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge)

	fwd := c.AddChain(&nftables.Chain{
		Name: "forward", Table: t, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
	})
	add := func(chain *nftables.Chain, parts ...[]expr.Any) {
		c.AddRule(&nftables.Rule{Table: t, Chain: chain, Exprs: rule(parts...)})
	}

	if nat {
		post := c.AddChain(&nftables.Chain{
			Name: "postrouting", Table: t, Type: nftables.ChainTypeNAT,
			Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
		})
		add(post, sourceIn(expr.CmpOpEq, subnet), notToBridge, []expr.Any{&expr.Masq{}})

		add(fwd, fromBridge, notToBridge, sourceIn(expr.CmpOpNeq, subnet), drop)
		add(fwd, toBridge, notFromBridge, established(false), drop)
	} else {
		add(fwd, fromBridge, notToBridge, drop)
		add(fwd, toBridge, notFromBridge, drop)

		in := c.AddChain(&nftables.Chain{
			Name: "input", Table: t, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookInput, Priority: nftables.ChainPriorityFilter,
		})
		add(in, fromBridge, established(true), accept)
		add(in, fromBridge, drop)
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("nftables table %s: %w", t.Name, err)
	}
	return nil
}

func removeFirewall(bridge string) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	c.DelTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)})
	if err := c.Flush(); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("removing nftables table %s: %w", tableName(bridge), err)
	}
	return nil
}
