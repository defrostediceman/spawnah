// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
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
	return ctBits(expr.CtKeySTATE, expr.CtStateBitESTABLISHED|expr.CtStateBitRELATED, want)
}

// ctBits matches a connection that has any of the bits, or none of them.
func ctBits(key expr.CtKey, bits uint32, want bool) []expr.Any {
	op := expr.CmpOpEq
	if want {
		op = expr.CmpOpNeq
	}
	return []expr.Any{
		&expr.Ct{Register: 1, Key: key},
		&expr.Bitwise{
			SourceRegister: 1, DestRegister: 1, Len: 4,
			Mask: binaryutil.NativeEndian.PutUint32(bits), Xor: []byte{0, 0, 0, 0},
		},
		&expr.Cmp{Op: op, Register: 1, Data: []byte{0, 0, 0, 0}},
	}
}

// Where an IPv4 header has its addresses.
const (
	sourceAddr = 12
	destAddr   = 16
)

func sourceIn(op expr.CmpOp, subnet netip.Prefix) []expr.Any { return addrIn(sourceAddr, op, subnet) }

func addrIn(offset uint32, op expr.CmpOp, subnet netip.Prefix) []expr.Any {
	return rule(isIPv4(), []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4},
	}, inPrefix(op, subnet))
}

// inPrefix matches the address in the register.
func inPrefix(op expr.CmpOp, subnet netip.Prefix) []expr.Any {
	network := subnet.Masked().Addr().As4()
	return []expr.Any{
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

// fwChain is one of a table's chains. One with no type has no hook: others jump
// to it.
type fwChain struct {
	name  string
	hook  nftables.ChainHook
	prio  nftables.ChainPriority
	typ   nftables.ChainType
	rules [][]expr.Any
}

// firewall is what a network's rules are made from.
type firewall struct {
	bridge string
	subnet netip.Prefix
	mode   Mode
	// apart keeps the guests from each other.
	apart    bool
	forwards []Forward
	// block is what the guests may open no connection to, but for dns, on
	// port 53.
	block Block
	dns   []netip.Addr
}

// planFirewall is the rules a network installs. Applying and checking both
// read it, so a rewrite that keeps the number of rules is still a change.
func planFirewall(fw firewall) []fwChain {
	bridge, subnet := fw.bridge, fw.subnet
	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	accept := []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}}
	fromBridge := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, bridge)
	toBridge := matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge)
	notFromBridge := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge)
	notToBridge := matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge)

	var forward, post [][]expr.Any
	judges, blocked, input := fw.block.rules(bridge, subnet, fw.dns)
	add := func(dst *[][]expr.Any, parts ...[]expr.Any) {
		*dst = append(*dst, rule(parts...))
	}
	// Guests kept apart at the bridge could otherwise reach each other through
	// the host.
	if fw.apart {
		add(&forward, fromBridge, toBridge, drop)
	}
	switch fw.mode {
	case NAT:
		add(&post, sourceIn(expr.CmpOpEq, subnet), notToBridge, []expr.Any{&expr.Masq{}})
		add(&forward, fromBridge, notToBridge, sourceIn(expr.CmpOpNeq, subnet), drop)
		forward = append(forward, blocked...)
		for _, f := range fw.forwards {
			add(&forward, f.accept(bridge))
		}
		add(&forward, toBridge, notFromBridge, established(false), drop)
	case Routed:
		add(&forward, fromBridge, notToBridge, sourceIn(expr.CmpOpNeq, subnet), drop)
		forward = append(forward, blocked...)
	case Switch:
		add(&forward, fromBridge, notToBridge, drop)
		add(&forward, toBridge, notFromBridge, drop)
		add(&input, fromBridge, drop)
	default:
		add(&forward, fromBridge, notToBridge, drop)
		add(&forward, toBridge, notFromBridge, drop)
		add(&input, fromBridge, established(true), accept)
		add(&input, fromBridge, drop)
	}
	chains := []fwChain{{
		name: "forward", hook: *nftables.ChainHookForward, prio: *nftables.ChainPriorityFilter,
		typ: nftables.ChainTypeFilter, rules: forward,
	}}
	if fw.mode == NAT {
		chains = append(chains, fwChain{
			name: "postrouting", hook: *nftables.ChainHookPostrouting, prio: *nftables.ChainPriorityNATSource,
			typ: nftables.ChainTypeNAT, rules: post,
		})
		chains = append(chains, forwardChains(bridge, fw.forwards)...)
	}
	chains = append(chains, judges...)
	if len(input) > 0 {
		chains = append(chains, fwChain{
			name: "input", hook: *nftables.ChainHookInput, prio: *nftables.ChainPriorityFilter,
			typ: nftables.ChainTypeFilter, rules: input,
		})
	}
	return chains
}

// netlinkBuffer is for all that is written and answered at once for a network
// with as many rules as a spec can ask for: the kernel takes a table's in one
// message, and answers each with a copy. Only root of the host's own, with
// CAP_NET_ADMIN there, as the daemon is, gets more than net.core.rmem_max and
// wmem_max. A test replaces it.
var netlinkBuffer = 4 << 20

// newRules is a connection that rules can be put in by.
func newRules() (*nftables.Conn, error) {
	return nftables.New(nftables.WithSockOptions(func(c *netlink.Conn) error {
		return errors.Join(c.SetReadBuffer(netlinkBuffer), c.SetWriteBuffer(netlinkBuffer))
	}))
}

func applyFirewall(fw firewall) error {
	c, err := newRules()
	if err != nil {
		return err
	}
	// Made, removed and made again in one transaction, so there is no moment
	// without the rules.
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(fw.bridge)})
	c.DelTable(t)
	t = c.AddTable(t)
	plan := planFirewall(fw)
	for _, ch := range plan { // all of them before a rule that jumps to one
		chain := &nftables.Chain{Name: ch.name, Table: t, Type: ch.typ}
		if ch.typ != "" {
			chain.Hooknum, chain.Priority = &ch.hook, &ch.prio
		}
		c.AddChain(chain)
	}
	for _, ch := range plan {
		for _, exprs := range ch.rules {
			c.AddRule(&nftables.Rule{Table: t, Chain: &nftables.Chain{Name: ch.name}, Exprs: exprs})
		}
	}
	if err := c.Flush(); err != nil {
		// An answer that did not fit the buffer is an error too, though the
		// kernel has taken the rules.
		if ok, e := firewallIntact(fw); e == nil && ok {
			return nil
		}
		return fmt.Errorf("nftables table %s: %w", t.Name, err)
	}
	return nil
}

// installFirewall applies the rules. Where the kernel will not take those of
// the ports, refused says why, and what is installed is the rest: neither the
// guests nor what keeps the outside from them waits for the ports.
func installFirewall(want firewall) (got firewall, refused, err error) {
	err = applyFirewall(want)
	if err == nil || len(want.forwards) == 0 {
		return want, nil, err
	}
	refused = err
	want.forwards = nil
	if ok, err := firewallIntact(want); err == nil && ok {
		return want, refused, nil
	}
	return want, refused, applyFirewall(want)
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
	case Switch:
		return map[string]wantChain{
			"forward": {*nftables.ChainHookForward, filter, forward},
			"input":   {*nftables.ChainHookInput, filter, 1},
		}
	}
	return map[string]wantChain{
		"forward": {*nftables.ChainHookForward, filter, forward},
		"input":   {*nftables.ChainHookInput, filter, 2},
	}
}

func firewallIntact(fw firewall) (bool, error) {
	c, err := nftables.New()
	if err != nil {
		return false, err
	}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return false, err
	}
	want := planFirewall(fw)
	found, ours := 0, 0
	for _, ch := range chains {
		if ch.Table == nil || ch.Table.Name != tableName(fw.bridge) {
			continue
		}
		ours++
		var w *fwChain
		for i := range want {
			if want[i].name == ch.Name {
				w = &want[i]
			}
		}
		if w == nil {
			return false, nil
		}
		if ch.Type != w.typ || w.typ != "" &&
			(ch.Hooknum == nil || *ch.Hooknum != w.hook || ch.Priority == nil || *ch.Priority != w.prio) {
			return false, nil
		}
		rules, err := readRules(ch.Table.Name, ch.Name)
		if err != nil {
			return false, err
		}
		if !rulesSame(rules, w.rules) {
			return false, nil
		}
		found++
	}
	return found == len(want) && ours == len(want), nil
}

// readRules is the library's GetRules, which (v0.3.0) reads no rule with a ct
// expression that has a direction: it wants four bytes, and the kernel gives
// one.
func readRules(table, chain string) ([]*nftables.Rule, error) {
	c, err := netlink.Dial(unix.NETLINK_NETFILTER, nil)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	names, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: unix.NFTA_RULE_TABLE, Data: []byte(table + "\x00")},
		{Type: unix.NFTA_RULE_CHAIN, Data: []byte(chain + "\x00")},
	})
	if err != nil {
		return nil, err
	}
	msgs, err := c.Execute(netlink.Message{
		Header: netlink.Header{Type: unix.NFNL_SUBSYS_NFTABLES<<8 | unix.NFT_MSG_GETRULE, Flags: netlink.Request | netlink.Dump},
		Data:   append([]byte{unix.NFPROTO_INET, 0, 0, 0}, names...),
	})
	if err != nil {
		return nil, err
	}
	var rules []*nftables.Rule
	for _, m := range msgs {
		ad, err := netlink.NewAttributeDecoder(m.Data[4:])
		if err != nil {
			return nil, err
		}
		r := &nftables.Rule{}
		for ad.Next() {
			if ad.Type() == unix.NFTA_RULE_EXPRESSIONS {
				ad.Nested(func(list *netlink.AttributeDecoder) error {
					for list.Next() {
						list.Nested(func(one *netlink.AttributeDecoder) error {
							e, err := readExpr(one)
							r.Exprs = append(r.Exprs, e)
							return err
						})
					}
					return nil
				})
			}
		}
		if err := ad.Err(); err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// readExpr reads one of the expressions that spawnah's rules are made of, and
// nil for any other.
func readExpr(ad *netlink.AttributeDecoder) (expr.Any, error) {
	name, data := "", []byte(nil)
	for ad.Next() {
		switch ad.Type() {
		case unix.NFTA_EXPR_NAME:
			name = ad.String()
		case unix.NFTA_EXPR_DATA:
			data = ad.Bytes()
		}
	}
	e := map[string]expr.Any{
		"bitwise": &expr.Bitwise{}, "cmp": &expr.Cmp{}, "ct": &expr.Ct{}, "fib": &expr.Fib{}, "immediate": &expr.Immediate{},
		"masq": &expr.Masq{}, "meta": &expr.Meta{}, "nat": &expr.NAT{}, "payload": &expr.Payload{},
	}[name]
	if e == nil {
		return nil, nil
	}
	const direction = 16 // where a ct expression has it, after the register & the key
	if ct, ok := e.(*expr.Ct); ok && len(data) > direction+4 {
		ct.Direction = uint32(data[direction+4]) << 24 // as ct makes it
		data = data[:direction]
	}
	err := expr.Unmarshal(unix.NFPROTO_INET, data, e)
	if imm, ok := e.(*expr.Immediate); ok && err == nil && imm.Register == unix.NFT_REG_VERDICT {
		e = &expr.Verdict{}
		err = expr.Unmarshal(unix.NFPROTO_INET, data, e)
	}
	return e, err
}

// rulesSame reports whether the kernel's rules are the ones that were asked
// for. Registers are left out: the kernel numbers them, and a changed
// verdict or match is what matters.
func rulesSame(got []*nftables.Rule, want [][]expr.Any) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if exprText(got[i].Exprs) != exprText(want[i]) {
			return false
		}
	}
	return true
}

func exprText(exprs []expr.Any) string {
	var b strings.Builder
	for _, e := range exprs {
		switch v := e.(type) {
		case *expr.Verdict:
			fmt.Fprintf(&b, "verdict %d %s|", v.Kind, v.Chain)
		case *expr.Cmp:
			fmt.Fprintf(&b, "cmp %d %x|", v.Op, v.Data)
		case *expr.Payload:
			fmt.Fprintf(&b, "payload %d %d %d|", v.Base, v.Offset, v.Len)
		case *expr.Meta:
			fmt.Fprintf(&b, "meta %d|", v.Key)
		case *expr.Bitwise:
			fmt.Fprintf(&b, "bit %d %x %x|", v.Len, bytesTrim(v.Mask), bytesTrim(v.Xor))
		case *expr.Ct:
			fmt.Fprintf(&b, "ct %d %d|", v.Key, v.Direction)
		case *expr.Masq:
			b.WriteString("masq|")
		case *expr.Immediate:
			fmt.Fprintf(&b, "imm %x|", v.Data)
		case *expr.NAT:
			fmt.Fprintf(&b, "nat %d %d|", v.Type, v.Family)
		case *expr.Fib:
			fmt.Fprintf(&b, "fib %t %t %t %t|", v.FlagDADDR, v.FlagIIF, v.ResultADDRTYPE, v.ResultOIF)
		default:
			fmt.Fprintf(&b, "%T|", e)
		}
	}
	return b.String()
}

// bytesTrim drops trailing zeros the kernel may add to a mask it was given.
func bytesTrim(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

// keepFirewall polls once a second rather than trusting netlink events, which
// can be dropped under load. each is called every time, and returns what the
// rules are to be then; have is what they were made from.
func keepFirewall(done <-chan struct{}, have firewall, logf func(string, ...any), each func() firewall) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var (
		errs     int       // checks in a row that could not be made
		restores int       // since the last line about them
		said     time.Time // when that line was
		failed   string    // why they could not be made the last time
	)
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		want := each()
		ok, err := firewallIntact(want)
		if err != nil {
			// A check that cannot be made says nothing about the rules.
			if errs++; errs == 1 {
				logf("checking the rules of network %s: %v", want.bridge, err)
			}
			if errs%3 != 0 {
				continue
			}
		} else {
			errs = 0
			if ok {
				failed = ""
				continue
			}
		}
		got, refused, err := installFirewall(want)
		if refused != nil && refused.Error() != failed {
			logf("network %s: its guests' ports are not published: %v", want.bridge, refused)
			failed = refused.Error()
		}
		if err != nil {
			if errs == 0 && err.Error() != failed {
				logf("putting back the rules of network %s: %v", want.bridge, err)
			}
			errs++
			failed = err.Error()
			continue
		}
		if err := cutStale(got); err != nil {
			logf("%v", err)
		}
		ports, dns := !slices.Equal(got.forwards, have.forwards), !slices.Equal(got.dns, have.dns)
		have = got
		if dns {
			logf("network %s: DNS servers its guests may reach: %v", want.bridge, want.dns)
		}
		if refused != nil {
			continue
		}
		failed = ""
		if ports {
			logf("network %s: published ports: %s", want.bridge, describeForwards(want.forwards))
		}
		if ports || dns {
			continue
		}
		// Something that removes them over and over is said once a minute,
		// not once a second.
		if restores++; time.Since(said) >= time.Minute {
			logf("the rules of network %s were changed or removed by something else and have been put back (%d time(s) in the last minute)", want.bridge, restores)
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
