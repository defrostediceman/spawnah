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

// applyFirewall installs the network's rules, replacing any it had.
//
//	nat:      masquerade what leaves the subnet by any other interface
//	isolated: drop everything forwarded between the bridge and anything else
func applyFirewall(bridge string, subnet netip.Prefix, nat bool) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)})
	c.FlushTable(t)

	if nat {
		post := c.AddChain(&nftables.Chain{
			Name: "postrouting", Table: t, Type: nftables.ChainTypeNAT,
			Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
		})
		network := subnet.Masked().Addr().As4()
		exprs := []expr.Any{
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			// ip saddr <subnet>
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: net.CIDRMask(subnet.Bits(), 32), Xor: []byte{0, 0, 0, 0}},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: network[:]},
		}
		exprs = append(exprs, matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge)...)
		exprs = append(exprs, &expr.Masq{})
		c.AddRule(&nftables.Rule{Table: t, Chain: post, Exprs: exprs})
	} else {
		fwd := c.AddChain(&nftables.Chain{
			Name: "forward", Table: t, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
		})
		out := append(matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, bridge), matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge)...)
		in := append(matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge), matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge)...)
		for _, exprs := range [][]expr.Any{out, in} {
			c.AddRule(&nftables.Rule{Table: t, Chain: fwd, Exprs: append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})})
		}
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
