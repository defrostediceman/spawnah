// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// A bridge trusts a frame's source addresses, so each guest is held to its own
// MAC and IP.

// Guest is a VM on the network: the port its tap is, and the MAC it was
// started with.
type Guest struct {
	Port string
	MAC  string
	// Forwards are the ports of the host's published for it on this network.
	Forwards []Forward
}

// guardChain holds each guest to its own addresses; apartChain, on networks
// that ask for it, keeps guests from each other.
const (
	guardChain = "guests"
	apartChain = "apart"
	tapPrefix  = "vt-"
)

type guard struct {
	bridge string
	pool   *Pool
	// guests lists the VMs on the network, or is nil for a network whose
	// VMs are not known, which is then not guarded.
	guests func() ([]Guest, error)
	apart  bool
	logf   func(string, ...any)

	mu      sync.Mutex
	last    []Guest
	applied string
	failing bool
}

type guardRule struct {
	port string
	mac  net.HardwareAddr
	// ips are the addresses the guest may send from, beside 0.0.0.0, which
	// one that is asking for an address uses.
	ips []netip.Addr
}

// refresh runs only from the once-a-second loop: a guest's packets must not
// be able to cause reads of the host's units.
func (g *guard) refresh() {
	if g.guests == nil {
		return
	}
	list, err := g.guests()
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		if !g.failing {
			g.logf("guard of network %s: the VMs on it could not be listed, keeping the last list: %v", g.bridge, err)
		}
		g.failing = true
		g.noteLive()
		return
	}
	g.failing = false
	g.last = list
	g.noteLive()
}

// portUp reports whether a guest's tap is still on the host. A test replaces it.
var portUp = func(name string) bool {
	_, err := netlink.LinkByName(name)
	return err == nil
}

// noteLive runs with g.mu held. A port that is still there keeps its address
// even after the lease has lapsed.
func (g *guard) noteLive() {
	if g.pool == nil {
		return
	}
	live := map[string]bool{}
	for _, guest := range g.last {
		if guest.Port != "" && guest.MAC != "" && portUp(guest.Port) {
			live[guest.MAC] = true
		}
	}
	g.pool.setLive(live)
}

// sync is also called before the DHCP ACK, so the guest's first frame from
// its address passes.
func (g *guard) sync(check bool) {
	if g.guests == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	rules := g.rules()
	want := describeGuard(rules)
	// On the DHCP server's way to an answer only what is wanted is looked
	// at: whether the kernel still has it is the once-a-second loop's to see.
	if want == g.applied && (!check || guardIntact(g.bridge, rules, g.apart)) {
		return
	}
	if err := applyGuard(g.bridge, rules, g.apart); err != nil {
		if g.applied != "failed" {
			g.logf("guard of network %s: %v", g.bridge, err)
		}
		g.applied = "failed"
		return
	}
	g.applied = want
}

func (g *guard) working() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.guests != nil && g.applied != "failed"
}

func (g *guard) rules() []guardRule {
	leased, reserved := g.pool.addresses()
	var out []guardRule
	for _, guest := range g.last {
		mac, err := net.ParseMAC(guest.MAC)
		if err != nil || len(mac) != 6 || guest.Port == "" {
			continue
		}
		r := guardRule{port: guest.Port, mac: mac}
		for _, ip := range []netip.Addr{leased[mac.String()], reserved[mac.String()]} {
			if ip.Is4() && (len(r.ips) == 0 || r.ips[0] != ip) {
				r.ips = append(r.ips, ip)
			}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].port < out[j].port })
	return out
}

func describeGuard(rules []guardRule) string {
	var b strings.Builder
	for _, r := range rules {
		fmt.Fprintf(&b, "%s %s %v\n", r.port, r.mac, r.ips)
	}
	return b.String()
}

// rulesPerGuest is how many rules applyGuard makes for each guest.
const rulesPerGuest = 10

var (
	protoIPv4  = []byte{0x08, 0x00}
	protoARP   = []byte{0x08, 0x06}
	protoVLAN  = []byte{0x81, 0x00}
	protoQinQ  = []byte{0x88, 0xa8}
	protoIPv6  = []byte{0x86, 0xdd}
	protoUDP   = []byte{17}
	portBOOTPS = []byte{0, 67}
)

func applyGuard(bridge string, rules []guardRule, apart bool) error {
	c, err := newRules()
	if err != nil {
		return err
	}
	// Made, removed and made again in one transaction, as the network's own
	// table is: there is no moment without the rules.
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyBridge, Name: tableName(bridge)})
	c.DelTable(t)
	t = c.AddTable(t)
	chain := c.AddChain(&nftables.Chain{
		Name: guardChain, Table: t, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityFilter,
	})
	var want [][]expr.Any
	for _, r := range rules {
		want = append(want, guestRules(r)...)
	}
	for _, exprs := range want {
		c.AddRule(&nftables.Rule{Table: t, Chain: chain, Exprs: exprs})
	}
	if apart {
		between := c.AddChain(&nftables.Chain{
			Name: apartChain, Table: t, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
		})
		c.AddRule(&nftables.Rule{Table: t, Chain: between, Exprs: apartRule(bridge)})
	}
	if err := c.Flush(); err != nil {
		if guardIntact(bridge, rules, apart) {
			return nil // as in applyFirewall
		}
		return fmt.Errorf("nftables bridge table %s: %w", t.Name, err)
	}
	return nil
}

func guestRules(r guardRule) [][]expr.Any {
	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	field := func(base expr.PayloadBase, offset, length uint32, op expr.CmpOp, value []byte) []expr.Any {
		return []expr.Any{
			&expr.Payload{DestRegister: 1, Base: base, Offset: offset, Len: length},
			&expr.Cmp{Op: op, Register: 1, Data: value},
		}
	}
	const (
		link      = expr.PayloadBaseLLHeader
		network   = expr.PayloadBaseNetworkHeader
		transport = expr.PayloadBaseTransportHeader
	)
	// etherType is the frame's own type; `meta protocol` would see past a tag
	// the kernel stripped.
	etherType := func(p []byte) []expr.Any { return field(link, 12, 2, expr.CmpOpEq, p) }
	proto := func(p []byte) []expr.Any {
		return []expr.Any{
			&expr.Meta{Key: expr.MetaKeyPROTOCOL, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: p},
		}
	}
	// udp matches an IPv4 UDP packet; byte 9 of the IPv4 header is its
	// protocol.
	udp := rule(proto(protoIPv4), field(network, 9, 1, expr.CmpOpEq, protoUDP))
	notOneOf := func(offset uint32, ips []netip.Addr) []expr.Any {
		out := field(network, offset, 4, expr.CmpOpNeq, []byte{0, 0, 0, 0})
		for _, ip := range ips {
			a := ip.As4()
			out = append(out, field(network, offset, 4, expr.CmpOpNeq, a[:])...)
		}
		return out
	}
	from := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, r.port)
	var out [][]expr.Any
	add := func(parts ...[]expr.Any) {
		out = append(out, rule(append([][]expr.Any{from}, parts...)...))
	}
	add(field(link, 6, 6, expr.CmpOpNeq, r.mac), drop)
	add(etherType(protoVLAN), drop)
	add(etherType(protoQinQ), drop)
	add(etherType(protoIPv6), drop)
	add(proto(protoARP), field(network, 8, 6, expr.CmpOpNeq, r.mac), drop)
	add(proto(protoARP), notOneOf(14, r.ips), drop)
	add(proto(protoIPv4), notOneOf(12, r.ips), drop)
	add(proto(protoIPv4), field(network, 12, 4, expr.CmpOpEq, []byte{0, 0, 0, 0}), field(network, 9, 1, expr.CmpOpNeq, protoUDP), drop)
	add(udp, field(transport, 0, 2, expr.CmpOpEq, portBOOTPS), drop)
	add(udp, field(transport, 2, 2, expr.CmpOpEq, portBOOTPS), field(transport, 36, 6, expr.CmpOpNeq, r.mac), drop)
	return out
}

// apartRule drops every frame from one guest tap to another.
func apartRule(bridge string) []expr.Any {
	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	// Every guest's tap starts "vt-": a VM's first card's is the machine's
	// name, or a sum where that is too long, and its further cards' a sum.
	tap := func(key expr.MetaKey) []expr.Any {
		return []expr.Any{
			&expr.Meta{Key: key, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte(tapPrefix)},
		}
	}
	return rule(matchIf(expr.MetaKeyBRIIIFNAME, expr.CmpOpEq, bridge),
		tap(expr.MetaKeyIIFNAME), tap(expr.MetaKeyOIFNAME), drop)
}

// guardIntact reports whether the guard table still has these rules, not
// merely the same number of them.
func guardIntact(bridge string, rules []guardRule, apart bool) bool {
	c, err := nftables.New()
	if err != nil {
		return false
	}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyBridge)
	if err != nil {
		return false
	}
	var wantGuests [][]expr.Any
	for _, r := range rules {
		wantGuests = append(wantGuests, guestRules(r)...)
	}
	want := map[string]struct {
		hook  nftables.ChainHook
		rules [][]expr.Any
	}{guardChain: {*nftables.ChainHookPrerouting, wantGuests}}
	if apart {
		want[apartChain] = struct {
			hook  nftables.ChainHook
			rules [][]expr.Any
		}{*nftables.ChainHookForward, [][]expr.Any{apartRule(bridge)}}
	}
	found, inTable := 0, 0
	for _, ch := range chains {
		if ch.Table == nil || ch.Table.Name != tableName(bridge) {
			continue
		}
		inTable++
		w, ok := want[ch.Name]
		if !ok {
			return false
		}
		if ch.Hooknum == nil || *ch.Hooknum != w.hook || ch.Priority == nil || *ch.Priority != *nftables.ChainPriorityFilter {
			return false
		}
		got, err := c.GetRules(ch.Table, ch)
		if err != nil || !rulesSame(got, w.rules) {
			return false
		}
		found++
	}
	return found == len(want) && inTable == len(want)
}

func removeGuard(bridge string) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	c.DelTable(&nftables.Table{Family: nftables.TableFamilyBridge, Name: tableName(bridge)})
	if err := c.Flush(); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("removing nftables bridge table %s: %w", tableName(bridge), err)
	}
	return nil
}
