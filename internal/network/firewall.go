// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// tableName is the network's own nftables table, so its rules are replaced or
// removed as a unit without touching anyone else's, as netavark does.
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

func applyFirewall(bridge string, subnet netip.Prefix, mode Mode, apart bool) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	// Made, removed and made again in one transaction, so there is no moment
	// without the rules.
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)})
	c.DelTable(t)
	t = c.AddTable(t)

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

	// Guests kept apart at the bridge could otherwise reach each other through
	// the host.
	if apart {
		add(fwd, fromBridge, toBridge, drop)
	}
	switch mode {
	case NAT:
		post := c.AddChain(&nftables.Chain{
			Name: "postrouting", Table: t, Type: nftables.ChainTypeNAT,
			Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
		})
		add(post, sourceIn(expr.CmpOpEq, subnet), notToBridge, []expr.Any{&expr.Masq{}})

		add(fwd, fromBridge, notToBridge, sourceIn(expr.CmpOpNeq, subnet), drop)
		add(fwd, toBridge, notFromBridge, established(false), drop)
	case Routed:
		add(fwd, fromBridge, notToBridge, sourceIn(expr.CmpOpNeq, subnet), drop)
	default:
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

type wantChain struct {
	hook  nftables.ChainHook
	prio  nftables.ChainPriority
	rules int
}

func wantChains(mode Mode, apart bool) map[string]wantChain {
	filter := *nftables.ChainPriorityFilter
	forward := 2
	if apart {
		forward++
	}
	switch mode {
	case NAT:
		return map[string]wantChain{
			"postrouting": {*nftables.ChainHookPostrouting, *nftables.ChainPriorityNATSource, 1},
			"forward":     {*nftables.ChainHookForward, filter, forward},
		}
	case Routed:
		return map[string]wantChain{"forward": {*nftables.ChainHookForward, filter, forward - 1}}
	}
	return map[string]wantChain{
		"forward": {*nftables.ChainHookForward, filter, forward},
		"input":   {*nftables.ChainHookInput, filter, 2},
	}
}

func firewallIntact(bridge string, mode Mode, apart bool) (bool, error) {
	c, err := nftables.New()
	if err != nil {
		return false, err
	}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return false, err
	}
	want := wantChains(mode, apart)
	found := 0
	for _, ch := range chains {
		w, ours := want[ch.Name]
		if ch.Table.Name != tableName(bridge) || !ours {
			continue
		}
		if ch.Hooknum == nil || *ch.Hooknum != w.hook || ch.Priority == nil || *ch.Priority != w.prio {
			return false, nil
		}
		rules, err := c.GetRules(ch.Table, ch)
		if err != nil {
			return false, err
		}
		if len(rules) != w.rules {
			return false, nil
		}
		found++
	}
	return found == len(want), nil
}

// keepFirewall polls once a second rather than trusting netlink events, which
// can be dropped under load.
func keepFirewall(done <-chan struct{}, bridge string, subnet netip.Prefix, mode Mode, apart bool, logf func(string, ...any), each func()) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var (
		errs     int       // checks in a row that could not be made
		restores int       // since the last line about them
		said     time.Time // when that line was
	)
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		each()
		ok, err := firewallIntact(bridge, mode, apart)
		if err != nil {
			// A check that cannot be made says nothing about the rules.
			if errs++; errs == 1 {
				logf("checking the rules of network %s: %v", bridge, err)
			}
			if errs%3 != 0 {
				continue
			}
		} else {
			errs = 0
			if ok {
				continue
			}
		}
		if err := applyFirewall(bridge, subnet, mode, apart); err != nil {
			if errs == 0 {
				logf("putting back the rules of network %s: %v", bridge, err)
			}
			errs++
			continue
		}
		// Something that removes them over and over is said once a minute,
		// not once a second.
		if restores++; time.Since(said) >= time.Minute {
			logf("the rules of network %s were changed or removed by something else and have been put back (%d time(s) in the last minute)", bridge, restores)
			restores, said = 0, time.Now()
		}
	}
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
