// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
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

var (
	protoIPv4  = []byte{0x08, 0x00}
	protoARP   = []byte{0x08, 0x06}
	protoVLAN  = []byte{0x81, 0x00}
	protoQinQ  = []byte{0x88, 0xa8}
	protoIPv6  = []byte{0x86, 0xdd}
	protoUDP   = []byte{17}
	portBOOTPS = []byte{0, 67}
)

// planGuard is the rules that hold the guests to their addresses and, if asked,
// apart.
func planGuard(bridge string, rules []guardRule, apart bool) []fwChain {
	var guests [][]expr.Any
	for _, r := range rules {
		guests = append(guests, guestRules(r)...)
	}
	chains := []fwChain{{
		name: guardChain, hook: *nftables.ChainHookPrerouting, prio: *nftables.ChainPriorityFilter,
		typ: nftables.ChainTypeFilter, rules: guests,
	}}
	if apart {
		chains = append(chains, fwChain{
			name: apartChain, hook: *nftables.ChainHookForward, prio: *nftables.ChainPriorityFilter,
			typ: nftables.ChainTypeFilter, rules: [][]expr.Any{apartRule(bridge)},
		})
	}
	return chains
}

func applyGuard(bridge string, rules []guardRule, apart bool) error {
	return applyTable(nftables.TableFamilyBridge, bridge, planGuard(bridge, rules, apart))
}

// guardIntact takes a check that cannot be made for rules that are gone: they
// are then put in again.
func guardIntact(bridge string, rules []guardRule, apart bool) bool {
	ok, err := tableIntact(nftables.TableFamilyBridge, bridge, planGuard(bridge, rules, apart))
	return err == nil && ok
}

func removeGuard(bridge string) error { return removeTable(nftables.TableFamilyBridge, bridge) }

func guestRules(r guardRule) [][]expr.Any {
	drop := verdict(expr.VerdictDrop, "")
	const (
		link      = expr.PayloadBaseLLHeader
		network   = expr.PayloadBaseNetworkHeader
		transport = expr.PayloadBaseTransportHeader
	)
	// etherType is the frame's own type; `meta protocol` would see past a tag
	// the kernel stripped.
	etherType := func(p []byte) []expr.Any { return field(link, 12, expr.CmpOpEq, p) }
	proto := func(p []byte) []expr.Any {
		return []expr.Any{
			&expr.Meta{Key: expr.MetaKeyPROTOCOL, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: p},
		}
	}
	// udp matches an IPv4 UDP packet; byte 9 of the IPv4 header is its
	// protocol.
	udp := rule(proto(protoIPv4), field(network, 9, expr.CmpOpEq, protoUDP))
	notOneOf := func(offset uint32, ips []netip.Addr) []expr.Any {
		out := field(network, offset, expr.CmpOpNeq, []byte{0, 0, 0, 0})
		for _, ip := range ips {
			a := ip.As4()
			out = append(out, field(network, offset, expr.CmpOpNeq, a[:])...)
		}
		return out
	}
	from := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, r.port)
	var out [][]expr.Any
	add := func(parts ...[]expr.Any) {
		out = append(out, rule(append([][]expr.Any{from}, parts...)...))
	}
	add(field(link, 6, expr.CmpOpNeq, r.mac), drop)
	add(etherType(protoVLAN), drop)
	add(etherType(protoQinQ), drop)
	add(etherType(protoIPv6), drop)
	add(proto(protoARP), field(network, 8, expr.CmpOpNeq, r.mac), drop)
	add(proto(protoARP), notOneOf(14, r.ips), drop)
	add(proto(protoIPv4), notOneOf(12, r.ips), drop)
	add(proto(protoIPv4), field(network, 12, expr.CmpOpEq, []byte{0, 0, 0, 0}), field(network, 9, expr.CmpOpNeq, protoUDP), drop)
	add(udp, field(transport, 0, expr.CmpOpEq, portBOOTPS), drop)
	add(udp, field(transport, 2, expr.CmpOpEq, portBOOTPS), field(transport, 36, expr.CmpOpNeq, r.mac), drop)
	return out
}

// apartRule drops every frame from one guest tap to another.
func apartRule(bridge string) []expr.Any {
	drop := verdict(expr.VerdictDrop, "")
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
