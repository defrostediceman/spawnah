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
	"golang.org/x/sys/unix"
)

// Guests on one network share a bridge, and a bridge takes a frame's word for
// who sent it: a guest that puts another's MAC or IP address on its frames
// gets the other's traffic. The guard is a second table, in the bridge
// family, that holds each VM's port to the MAC its unit gave it and the
// address the network leased or reserved for it. It is separate from the
// network's own table because that one is for routed packets and never sees
// a frame that goes from one guest to another.

// Guest is a VM on the network: the port its tap is, and the MAC it was
// started with.
type Guest struct {
	Port string
	MAC  string
}

// guardChain holds each guest to its own addresses; apartChain, on networks
// that ask for it, keeps guests from each other.
const (
	guardChain = "guests"
	apartChain = "apart"
	// tapPrefix begins the name of every VM's tap.
	tapPrefix = "vt-"
)

// guard keeps a network's guard table in step with the VMs on it and their
// addresses.
type guard struct {
	bridge string
	pool   *Pool
	// guests lists the VMs on the network, or is nil for a network whose
	// VMs are not known, which is then not guarded.
	guests func() ([]Guest, error)
	// apart keeps the guests from reaching each other.
	apart bool
	logf  func(string, ...any)

	mu sync.Mutex
	// last is the list guests last gave, kept for when it cannot be asked.
	last []Guest
	// applied describes the rules in the kernel, as far as this knows.
	applied string
	failing bool
}

// guardRule is what one guest's port is held to.
type guardRule struct {
	port string
	mac  net.HardwareAddr
	// ips are the addresses the guest may send from, beside 0.0.0.0, which
	// one that is asking for an address uses.
	ips []netip.Addr
}

// refresh asks who the guests are. Called from the daemon's once-a-second
// loop only: it reads the host's units, which a guest's packets must not be
// able to cause.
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
		return
	}
	g.failing = false
	g.last = list
}

// sync makes the kernel's rules match the guests and their addresses now. It
// is called once a second, and by the DHCP server before it tells a guest an
// address is its own, so the guest's first frame from that address passes.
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
	if want == g.applied && (!check || guardIntact(g.bridge, len(rules), g.apart)) {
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

// working reports whether the kernel has the guard's rules, as far as the
// last attempt to put them there went.
func (g *guard) working() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.guests != nil && g.applied != "failed"
}

// rules works out each guest's rule. Callers hold g.mu.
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
const rulesPerGuest = 9

// Protocol numbers as a frame carries them.
var (
	protoIPv4  = []byte{0x08, 0x00}
	protoARP   = []byte{0x08, 0x06}
	protoVLAN  = []byte{0x81, 0x00}
	protoQinQ  = []byte{0x88, 0xa8}
	protoUDP   = []byte{17}
	portBOOTPS = []byte{0, 67}
)

// applyGuard replaces the network's guard table. For each guest's port:
//
//   - drop a frame whose source MAC is not the guest's
//   - drop a tagged frame, of either kind of tag: what is inside one is not
//     seen by the rules below, and nothing on the network uses tags
//   - drop an ARP packet that names another MAC as its sender
//   - drop an ARP packet that claims an address which is not the guest's
//   - drop an IPv4 packet from an address which is not the guest's
//   - drop an IPv4 packet from 0.0.0.0 that is not UDP: only asking for an
//     address needs that source
//   - drop what a DHCP server sends: guests are clients, and one that
//     answers the others would hand them its own router
//   - drop a DHCP request made in another client's name, which is how one
//     guest would give up another's lease for it
//
// A guest with no address yet may only use 0.0.0.0. A port that belongs to
// no known guest is not touched.
//
// With apart, a second chain drops every frame the bridge would pass from
// one VM's tap to another's. The host is not a port of its own bridge, so
// guests still reach it, and through it the outside; what they lose is each
// other, broadcasts included.
func applyGuard(bridge string, rules []guardRule, apart bool) error {
	c, err := nftables.New()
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
	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	// field compares bytes of a header with a value.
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
	// etherType is the type the frame itself carries, which for a tagged
	// frame is the tag's: `meta protocol` would give what is under an outer
	// tag the kernel has already taken off.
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
	// notOneOf matches when the four bytes at offset are none of the guest's
	// addresses and not 0.0.0.0.
	notOneOf := func(offset uint32, ips []netip.Addr) []expr.Any {
		out := field(network, offset, 4, expr.CmpOpNeq, []byte{0, 0, 0, 0})
		for _, ip := range ips {
			a := ip.As4()
			out = append(out, field(network, offset, 4, expr.CmpOpNeq, a[:])...)
		}
		return out
	}
	for _, r := range rules {
		from := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, r.port)
		add := func(parts ...[]expr.Any) {
			c.AddRule(&nftables.Rule{Table: t, Chain: chain, Exprs: rule(append([][]expr.Any{from}, parts...)...)})
		}
		add(field(link, 6, 6, expr.CmpOpNeq, r.mac), drop)
		add(etherType(protoVLAN), drop)
		add(etherType(protoQinQ), drop)
		// In an ARP packet the sender's MAC is at byte 8 and its address at 14.
		add(proto(protoARP), field(network, 8, 6, expr.CmpOpNeq, r.mac), drop)
		add(proto(protoARP), notOneOf(14, r.ips), drop)
		// In an IPv4 packet the source address is at byte 12.
		add(proto(protoIPv4), notOneOf(12, r.ips), drop)
		add(proto(protoIPv4), field(network, 12, 4, expr.CmpOpEq, []byte{0, 0, 0, 0}), field(network, 9, 1, expr.CmpOpNeq, protoUDP), drop)
		// A UDP header begins with the source port, then the destination.
		add(udp, field(transport, 0, 2, expr.CmpOpEq, portBOOTPS), drop)
		// A DHCP message follows the 8 bytes of UDP header, and the
		// client's MAC is at its byte 28.
		add(udp, field(transport, 2, 2, expr.CmpOpEq, portBOOTPS), field(transport, 36, 6, expr.CmpOpNeq, r.mac), drop)
	}
	if apart {
		between := c.AddChain(&nftables.Chain{
			Name: apartChain, Table: t, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
		})
		// vmspawn names every VM's tap "vt-" and the machine's name, and
		// spawnah a VM's further cards' taps "vt-" and a sum. The
		// bridge is named too: taps of other networks' VMs are on other
		// bridges, and none of this one's business.
		tap := func(key expr.MetaKey) []expr.Any {
			return []expr.Any{
				&expr.Meta{Key: key, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte(tapPrefix)},
			}
		}
		c.AddRule(&nftables.Rule{Table: t, Chain: between, Exprs: rule(
			matchIf(expr.MetaKeyBRIIIFNAME, expr.CmpOpEq, bridge),
			tap(expr.MetaKeyIIFNAME), tap(expr.MetaKeyOIFNAME), drop)})
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("nftables bridge table %s: %w", t.Name, err)
	}
	return nil
}

// guardIntact reports whether the guard table still has its chain, on its
// hook, with the rules of that many guests. What removes rules removes them
// whole, as with the network's own table.
func guardIntact(bridge string, guests int, apart bool) bool {
	c, err := nftables.New()
	if err != nil {
		return false
	}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyBridge)
	if err != nil {
		return false
	}
	want := map[string]struct {
		hook  nftables.ChainHook
		rules int
	}{guardChain: {*nftables.ChainHookPrerouting, guests * rulesPerGuest}}
	if apart {
		want[apartChain] = struct {
			hook  nftables.ChainHook
			rules int
		}{*nftables.ChainHookForward, 1}
	}
	found := 0
	for _, ch := range chains {
		w, ours := want[ch.Name]
		if ch.Table.Name != tableName(bridge) || !ours {
			continue
		}
		if ch.Hooknum == nil || *ch.Hooknum != w.hook || ch.Priority == nil || *ch.Priority != *nftables.ChainPriorityFilter {
			return false
		}
		rules, err := c.GetRules(ch.Table, ch)
		if err != nil || len(rules) != w.rules {
			return false
		}
		found++
	}
	return found == len(want)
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
