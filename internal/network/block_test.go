// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/nftables/expr"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/config"
)

// A network that blocks nothing has the rules it had, whatever the DNS
// servers, and one that does has them between what holds a guest to its
// address and the ports.
func TestBlockRules(t *testing.T) {
	block := Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	for _, mode := range []Mode{NAT, Routed} {
		fw := firewall{bridge: "sp-x", subnet: fwdSubnet, mode: mode}
		plain := planFirewall(fw)
		fw.dns = []netip.Addr{netip.MustParseAddr("192.0.2.9")}
		if got := planFirewall(fw); len(got) != len(plain) || len(got[0].rules) != len(plain[0].rules) {
			t.Errorf("%v: DNS servers alone change the rules", mode)
		}
		fw.block = block
		chains := planFirewall(fw)
		if len(chains) != len(plain)+2 || chains[len(chains)-1].name != "input" {
			t.Fatalf("%v: %d chains, %d with nothing blocked", mode, len(chains), len(plain))
		}
		forward, input := chains[0].rules, chains[len(chains)-1].rules
		if exprText(forward[0]) != exprText(plain[0].rules[0]) {
			t.Errorf("%v: the first rule is %s", mode, exprText(forward[0]))
		}
		if last := input[len(input)-1]; exprText(last) != exprText(rule(matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, "sp-x"), []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}})) {
			t.Errorf("%v: the host's last rule is %s", mode, exprText(last))
		}
	}
}

// As many networks blocked as a spec can have, with the most ports.
func TestMostBlocked(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	entries := []string{config.BlockHost, config.BlockPrivate}
	for i := range config.MaxBlock - len(entries) {
		entries = append(entries, fmt.Sprintf("198.51.100.%d/32", i))
	}
	host, nets, err := config.ParseBlock(entries)
	must(t, err)
	fw := fwdNAT(true, mostPorts()...)
	fw.block = Block{Host: host, Nets: nets}
	for i := range 6 {
		fw.dns = append(fw.dns, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)})) //nolint:gosec // it fits
	}
	atLimits(t, fw)
	fw.block.Host = false // more rules
	atLimits(t, fw)
}

// The servers a guest was told of stay in reach until it has asked again.
func TestDHCPGivenResolvers(t *testing.T) {
	p, now := testPool(t, "10.62.0.0/24")
	s := newDHCPServer(p, true, true, t.Logf)
	var host []net.IP
	s.resolvers = func() []net.IP { return host }
	one, two := net.IPv4(192, 0, 2, 1), net.IPv4(192, 0, 2, 2)
	for _, step := range []struct {
		name  string
		after time.Duration
		host  []net.IP
		want  string
	}{
		{"none yet", 0, nil, "[]"},
		{"both", time.Second, []net.IP{two, one}, "[192.0.2.1 192.0.2.2]"},
		{"one, two still on record", time.Minute, []net.IP{one}, "[192.0.2.1 192.0.2.2]"},
		{"two's leases have ended", LeaseTime, []net.IP{one}, "[192.0.2.1]"},
		{"none for long: guests are told the last", 3 * LeaseTime, nil, "[192.0.2.1]"},
	} {
		host, *now = step.host, now.Add(step.after)
		if got := fmt.Sprint(s.given()); got != step.want {
			t.Errorf("%s: %s, want %s", step.name, got, step.want)
		}
	}
	if got := newDHCPServer(p, true, false, t.Logf).given(); len(got) != 0 {
		t.Errorf("a network that gives no DNS servers lets guests reach %v", got)
	}
}

// addAddr gives an interface one more address.
func (l *fwdLab) addAddr(ns netns.NsHandle, ifname, addr string) {
	l.t.Helper()
	l.in(ns, func() {
		link, err := netlink.LinkByName(ifname)
		must(l.t, err)
		a, err := netlink.ParseAddr(addr)
		must(l.t, err)
		must(l.t, netlink.AddrAdd(link, a))
	})
}

// newBlockLab makes a fwdLab whose machine outside is a LAN's, 192.0.2.9 and
// 192.168.9.9, and the internet's, 198.51.100.9, and whose host has a second
// network, with a guest at 10.78.0.20.
func newBlockLab(t *testing.T) (l *fwdLab, second netns.NsHandle) {
	t.Helper()
	l = newFwdLab(t)
	l.addAddr(l.other, "eth0", "192.0.2.8/24")
	l.addAddr(l.other, "eth0", "198.51.100.9/24")
	l.addAddr(l.other, "eth0", "192.168.9.9/24")
	l.in(l.host, func() {
		must(t, netlink.RouteAdd(&netlink.Route{Gw: net.ParseIP("192.0.2.9")}))
		var err error
		second, err = netns.New()
		must(t, err)
		must(t, netns.Set(l.host))
	})
	l.addSecond(second)
	// Each at its own address, as a datagram's answer would otherwise come
	// from the first.
	for _, addr := range []string{"192.0.2.8", "192.0.2.9", "192.168.9.9", "198.51.100.9"} {
		l.serveAt(l.other, "out", addr, 53, 80)
	}
	l.serve(l.host, "host", 53)
	l.serve(second, "c", 443, 53)
	return l, second
}

// Guests open no connection to what is blocked, by any way round, and all
// else goes on.
func TestBlockConnections(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l, second := newBlockLab(t)
	c := netip.MustParseAddr("10.78.0.20")
	web := Forward{HostPort: 9443, Guest: c, GuestPort: 443}
	// A DNS server that is a guest of the second network's, at a port of the
	// host's.
	dns := Forward{Host: netip.MustParseAddr("192.0.2.7"), HostPort: 53, UDP: true, Guest: c, GuestPort: 53}
	must(t, applyFirewall(firewall{bridge: secondBridge, subnet: secondSubnet, mode: NAT, forwards: []Forward{web, dns}}))

	lan := netip.MustParsePrefix("192.0.2.0/24")
	private := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.168.0.0/16")}
	servers := []netip.Addr{netip.MustParseAddr("192.0.2.7"), netip.MustParseAddr("192.0.2.9")}

	for _, mode := range []Mode{NAT, Routed} {
		// The source the outside and the second network's guest see.
		out, viaSecond := "192.0.2.1", "10.77.0.20"
		if mode == NAT {
			viaSecond = "10.78.0.1"
		} else {
			out = "10.77.0.20"
		}
		for _, tc := range []struct {
			name  string
			block Block
			// Whether each is let through.
			lan, homeLAN, host, gateway, published, publishedLAN bool
		}{
			{"nothing", Block{}, true, true, true, true, true, true},
			{"the LAN", Block{Nets: []netip.Prefix{lan}}, false, true, false, true, true, false},
			{"the host", Block{Host: true}, true, true, false, false, false, false},
			{"private", Block{Nets: private}, true, false, true, false, false, false},
			{"all three", Block{Host: true, Nets: append([]netip.Prefix{lan}, private...)}, false, false, false, false, false, false},
			{"everything", Block{Nets: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}, false, false, false, false, false, false},
		} {
			fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, block: tc.block, dns: servers}
			if mode == NAT {
				fw.forwards = []Forward{fwdWeb}
			}
			must(t, applyFirewall(fw))
			// A question may come from the port one of the last round did.
			must(t, forget(func(flow) bool { return true }))
			if ok, err := firewallIntact(fw); err != nil || !ok {
				t.Fatalf("%v, %s: the kernel's rules are not the ones asked for: %v %v", mode, tc.name, ok, err)
			}
			if !tc.block.empty() {
				bare := fw
				bare.block = Block{}
				if ok, err := firewallIntact(bare); err != nil || ok {
					t.Errorf("%v, %s: rules that block count as those that do not", mode, tc.name)
				}
				bare = fw
				bare.dns = servers[1:]
				if ok, err := firewallIntact(bare); err != nil || ok {
					t.Errorf("%v, %s: other DNS servers are not seen", mode, tc.name)
				}
			}
			q := func(what, proto, addr string, through bool, answer string) question {
				if !through {
					answer = ""
				}
				return question{l.a, what, proto, addr, answer}
			}
			l.check(fmt.Sprintf("%v, blocking %s", mode, tc.name),
				q("internet", "tcp", "198.51.100.9:80", tc.name != "everything", "out:80 from "+out),
				q("internet", "udp", "198.51.100.9:80", tc.name != "everything", "out:80 from "+out),
				q("LAN", "tcp", "192.0.2.9:80", tc.lan, "out:80 from "+out),
				q("LAN", "udp", "192.0.2.9:80", tc.lan, "out:80 from "+out),
				q("private LAN", "tcp", "192.168.9.9:80", tc.homeLAN, "out:80 from "+out),
				q("a DNS server", "udp", "192.0.2.9:53", true, "out:53 from "+out),
				q("a DNS server", "tcp", "192.0.2.9:53", true, "out:53 from "+out),
				q("a server that is not one of them", "udp", "192.168.9.9:53", tc.homeLAN, "out:53 from "+out),
				q("the host as a DNS server", "tcp", "192.0.2.7:53", true, "host:53 from 10.77.0.20"),
				q("a DNS server behind the host's port", "udp", "192.0.2.7:53", true, "c:53 from "+viaSecond),
				q("the host's address on the LAN", "tcp", "192.0.2.1:22", tc.host, "host:22 from 10.77.0.20"),
				q("the DNS server's other ports", "tcp", "192.0.2.7:22", tc.host, "host:22 from 10.77.0.20"),
				q("the gateway", "tcp", "10.77.0.1:22", tc.gateway, "host:22 from 10.77.0.20"),
				q("the gateway", "udp", "10.77.0.1:22", tc.gateway, "host:22 from 10.77.0.20"),
				q("the host's address on another network", "tcp", "10.78.0.1:22", tc.gateway, "host:22 from 10.77.0.20"),
				q("a port published at the gateway", "tcp", "10.77.0.1:9443", tc.published, "c:443 from "+viaSecond),
				q("a port published on the LAN", "tcp", "192.0.2.1:9443", tc.publishedLAN, "c:443 from "+viaSecond),
				q("the second network's guest, directly", "tcp", "10.78.0.20:443", false, ""),
				q("the guest beside it", "tcp", "10.77.0.30:443", true, "b:443 from 10.77.0.20"),
				question{l.host, "the host", "tcp", "10.77.0.20:443", "a:443 from 10.77.0.1"},
				question{l.host, "the host", "udp", "10.77.0.20:443", "a:443 from 10.77.0.1"},
				question{l.other, "the outside, by a published port or by routing", "tcp",
					map[Mode]string{NAT: "192.0.2.1:8443", Routed: "10.77.0.20:443"}[mode], "a:443 from 192.0.2.9"},
			)
		}
	}

	// A second network that is routed is reached directly, unless blocked.
	must(t, applyFirewall(firewall{bridge: secondBridge, subnet: secondSubnet, mode: Routed}))
	for name, tc := range map[string]struct {
		block Block
		want  string
	}{"nothing": {Block{}, "c:443 from 10.77.0.20"}, "private": {Block{Nets: private}, ""}} {
		must(t, applyFirewall(firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: Routed, block: tc.block}))
		l.check("a routed network, blocking "+name, question{l.a, "directly", "tcp", "10.78.0.20:443", tc.want},
			question{second, "its guest", "tcp", "10.77.0.20:443", "a:443 from 10.78.0.20"})
	}
}

// keepAsking sends to an address, from a port of its own, for as long as the
// test runs, and counts what comes back.
func (l *fwdLab) keepAsking(ns netns.NsHandle, proto string, from int, addr string) *atomic.Int64 {
	l.t.Helper()
	heard := new(atomic.Int64)
	l.in(ns, func() {
		d := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.UDPAddr{Port: from}}
		if proto == "tcp" {
			d.LocalAddr = &net.TCPAddr{Port: from}
		}
		c, err := d.Dial(proto+"4", addr)
		must(l.t, err)
		l.t.Cleanup(func() { _ = c.Close() })
		l.exchange(heard, c.Read, c.Write)
	})
	return heard
}

// exchange writes every so often, and counts what is read.
func (l *fwdLab) exchange(heard *atomic.Int64, read, write func([]byte) (int, error)) {
	go func() {
		buf := make([]byte, 64)
		// A datagram that was refused is told of by the next read or write.
		for {
			if _, err := read(buf); err == nil {
				heard.Add(1)
			} else if !errors.Is(err, unix.ECONNREFUSED) {
				return
			}
		}
	}()
	go func() {
		for l.t.Context().Err() == nil {
			_, _ = write([]byte("?"))
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

// talkOn listens on a port and, once it has heard from someone, sends to them
// unasked from then on. It counts what it hears.
func (l *fwdLab) talkOn(ns netns.NsHandle, port int) (udp, tcp *atomic.Int64) {
	l.t.Helper()
	udp, tcp = new(atomic.Int64), new(atomic.Int64)
	l.in(ns, func() {
		ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", port))
		must(l.t, err)
		l.t.Cleanup(func() { _ = ln.Close() })
		go func() {
			if c, err := ln.Accept(); err == nil {
				l.exchange(tcp, c.Read, c.Write)
			}
		}()
		pc, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", port))
		must(l.t, err)
		l.t.Cleanup(func() { _ = pc.Close() })
		go func() {
			_, to, err := pc.ReadFrom(make([]byte, 64))
			if err != nil {
				return
			}
			l.exchange(udp, func(b []byte) (int, error) { n, _, err := pc.ReadFrom(b); return n, err },
				func(b []byte) (int, error) { return pc.WriteTo(b, to) })
		}()
	})
	return udp, tcp
}

// goesOn reports whether a count grows within a time.
func goesOn(count *atomic.Int64, within time.Duration) bool {
	was := count.Load()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if count.Load() > was {
			return true
		}
	}
	return false
}

// What guests had open when a block comes, or opened while its rules were
// gone, ends, whichever end goes on sending. What they may reach goes on.
func TestBlockOldFlowsNAT(t *testing.T)    { testOldFlows(t, NAT) }
func TestBlockOldFlowsRouted(t *testing.T) { testOldFlows(t, Routed) }

func testOldFlows(t *testing.T, mode Mode) {
	if !inNamespaces(t) {
		return
	}
	if err := unix.Mount("sysfs", "/sys", "sysfs", 0, ""); err != nil {
		t.Skipf("no /sys of its own here: %v", err)
	}
	l, _ := newBlockLab(t)
	dir := t.TempDir()
	forwardDir, bridgeLockDir = filepath.Join(dir, "forward"), dir
	conf := filepath.Join(dir, "resolv.conf")
	resolvConfs = []string{conf}
	must(t, os.WriteFile(conf, []byte("nameserver 192.0.2.9\n"), 0o600))
	// A port of the host's leads to the second network's guest.
	must(t, applyFirewall(firewall{bridge: secondBridge, subnet: secondSubnet, mode: NAT,
		forwards: []Forward{{HostPort: 9443, UDP: true, Guest: netip.MustParseAddr("10.78.0.20"), GuestPort: 443}}}))

	start := func(block Block) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Config{Bridge: fwdBridge, Subnet: fwdSubnet, Mode: mode, Block: block, LeaseFile: filepath.Join(dir, "leases.json"), Logf: t.Logf})
		}()
		want := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, block: block}
		if !block.empty() {
			want.dns = []netip.Addr{netip.MustParseAddr("192.0.2.9")}
		}
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if ok, err := firewallIntact(want); err == nil && ok {
				break
			}
			if time.Now().After(end) {
				t.Fatal("the rules are not there")
			}
		}
		// The bridge is a new one, as after any restart.
		br, err := netlink.LinkByName(fwdBridge)
		must(t, err)
		for _, port := range []string{"vt-a", "vt-b"} {
			link, err := netlink.LinkByName(port)
			must(t, err)
			must(t, netlink.LinkSetMaster(link, br))
		}
		l.in(l.a, func() {
			known, err := netlink.NeighList(0, netlink.FAMILY_V4)
			must(t, err)
			for _, n := range known {
				_ = netlink.NeighDel(&n)
			}
		})
		return func() { cancel(); must(t, <-done) }
	}

	lanUDP, lanTCP := l.talkOn(l.other, 7000)
	hostUDP, hostTCP := l.talkOn(l.host, 7000)
	stop := start(Block{})
	heard := func(proto string, from int, addr string) *atomic.Int64 { return l.keepAsking(l.a, proto, from, addr) }
	goOn := map[string]*atomic.Int64{
		"the internet": heard("udp", 5001, "198.51.100.9:80"),
		"DNS":          heard("udp", 5002, "192.0.2.9:53"),
	}
	end := map[string]*atomic.Int64{
		"the LAN":                  heard("udp", 5003, "192.0.2.9:80"),
		"the host":                 heard("udp", 5004, "10.77.0.1:22"),
		"a port the host sends on": heard("udp", 5005, "192.0.2.1:9443"),
		"the LAN's end, over UDP":  lanUDP,
		"the LAN's end, over TCP":  lanTCP,
		"the host's end, over UDP": hostUDP,
		"the host's end, over TCP": hostTCP,
	}
	talked := map[string]*atomic.Int64{}
	for i, proto := range []string{"udp", "tcp"} {
		talked["the LAN that talks on, over "+proto] = heard(proto, 5006+i, "192.0.2.9:7000")
		heard(proto, 5008+i, "10.77.0.1:7000")
	}
	if mode == NAT {
		// On a routed network the outside may send to the guests anyway.
		maps.Copy(end, talked)
	}
	check := func(when string, counts map[string]*atomic.Int64, want bool) {
		t.Helper()
		for what, count := range counts {
			within := 5 * time.Second
			if !want {
				within = 400 * time.Millisecond
			}
			if goesOn(count, within) != want {
				t.Errorf("%s: %s: goes on: %v, want %v", when, what, !want, want)
			}
		}
	}
	check("with no block", goOn, true)
	check("with no block", end, true)
	stop()

	block := Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
	if mode == Routed {
		// Without the host, only the label says what its port was asked by.
		block = Block{Nets: append(block.Nets, netip.MustParsePrefix("10.77.0.1/32"))}
	}
	stop = start(block)
	check("with a block", goOn, true)
	check("with a block", end, false)

	// In the second before the rules are back, some get through again.
	asked := map[string]*atomic.Int64{}
	for _, what := range []string{"the LAN", "the host"} {
		asked[what] = end[what]
	}
	through := false
	for try := 0; try < 10 && !through; try++ {
		must(t, removeFirewall(fwdBridge))
		through = goesOn(asked["the LAN"], 300*time.Millisecond) && goesOn(asked["the host"], 300*time.Millisecond)
		time.Sleep(1200 * time.Millisecond) // until they are back
	}
	if !through {
		t.Error("nothing got through while the rules were gone")
	}
	check("once the rules are back", goOn, true)
	check("once the rules are back", asked, false)
	stop()
}

// Rules put in again, as for another guest's port, judge what is open by what
// holds now, not by what held when it was opened.
func TestBlockChangedUnderFlows(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l, _ := newBlockLab(t)
	prefixes := func(list ...string) (nets []netip.Prefix) {
		for _, p := range list {
			nets = append(nets, netip.MustParsePrefix(p))
		}
		return nets
	}
	install := func(fw firewall) {
		t.Helper()
		got, refused, err := installFirewall(fw)
		must(t, err)
		if refused != nil {
			t.Fatal(refused)
		}
		must(t, cutStale(got))
		must(t, cutBlocked(got))
	}
	check := func(what string, count *atomic.Int64, want bool) {
		t.Helper()
		within := 5 * time.Second
		if !want {
			time.Sleep(200 * time.Millisecond) // what is on its way
			within = time.Second
		}
		if goesOn(count, within) != want {
			t.Errorf("%s goes on: %v", what, !want)
		}
	}
	port := 5300
	ask := func(addr string) *atomic.Int64 {
		port++
		return l.keepAsking(l.a, "udp", port, addr)
	}
	for _, mode := range []Mode{NAT, Routed} {
		fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, block: Block{Host: true, Nets: prefixes("192.0.2.0/24")},
			dns: []netip.Addr{netip.MustParseAddr("10.77.0.1"), netip.MustParseAddr("192.0.2.9")}}
		install(fw)
		host, lan := ask("10.77.0.1:53"), ask("192.0.2.9:53")
		check(fmt.Sprintf("%v: DNS from the host", mode), host, true)
		check(fmt.Sprintf("%v: DNS from the LAN", mode), lan, true)
		fw.dns = []netip.Addr{netip.MustParseAddr("192.0.2.8")}
		install(fw)
		check(fmt.Sprintf("%v: DNS from the host, which gives none now", mode), host, false)
		check(fmt.Sprintf("%v: DNS from the LAN, which gives none now", mode), lan, false)

		fw.dns, fw.block = nil, Block{Nets: prefixes("203.0.113.0/24")}
		install(fw)
		host = ask("10.77.0.1:22")
		check(fmt.Sprintf("%v: the host", mode), host, true)
		fw.block.Nets = prefixes("203.0.113.0/24", "10.77.0.1/32")
		install(fw)
		check(fmt.Sprintf("%v: the host, blocked", mode), host, false)
		fw.block.Nets = prefixes("203.0.113.0/24")
		install(fw)
		check(fmt.Sprintf("%v: the host, not blocked any more", mode), host, true)
	}
}

// What the host opened to a guest's port from its address on the network is
// the host's own, and goes on when the rules are put in again.
func TestBlockKeepsTheHostsOwn(t *testing.T) {
	fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: NAT, block: Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}}
	gateway, guest := netip.MustParseAddr("10.77.0.1"), netip.MustParseAddr("10.77.0.20")
	for _, c := range []struct {
		from netip.Addr
		want bool
	}{{gateway, false}, {guest, true}} {
		if got := fw.cuts(flow{ConntrackFlow: &netlink.ConntrackFlow{}, from: c.from, asked: gateway, got: guest, back: c.from}); got != c.want {
			t.Errorf("one from %s to a port of the host's is cut: %v", c.from, got)
		}
	}
}

// The network's daemon blocks from its start, follows the host's DNS servers,
// serves DHCP all the while, and puts back rules that are removed, also when
// the ports are refused.
func TestBlockDaemon(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	if err := unix.Mount("sysfs", "/sys", "sysfs", 0, ""); err != nil {
		t.Skipf("no /sys of its own here: %v", err)
	}
	l, _ := newBlockLab(t)
	dir := t.TempDir()
	forwardDir, bridgeLockDir = filepath.Join(dir, "forward"), dir
	conf := filepath.Join(dir, "resolv.conf")
	resolvConfs = []string{conf}
	resolver := func(ip string) { must(t, os.WriteFile(conf, []byte("nameserver "+ip+"\n"), 0o600)) }
	resolver("192.0.2.9")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	block := Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
	go func() {
		done <- Run(ctx, Config{Bridge: fwdBridge, Subnet: fwdSubnet, Mode: NAT, Block: block, LeaseFile: filepath.Join(dir, "leases.json"), Logf: t.Logf,
			Guests: func() ([]Guest, error) { return nil, nil }})
	}()
	eventually := func(what string, dns ...string) {
		t.Helper()
		want := fwdNAT(false)
		want.block = block
		for _, ip := range dns {
			want.dns = append(want.dns, netip.MustParseAddr(ip))
		}
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if ok, err := firewallIntact(want); err == nil && ok {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("%s: the network ended: %v", what, err)
			default:
			}
		}
		t.Fatalf("%s: the rules are not there", what)
	}
	held := []question{
		{l.a, "LAN", "tcp", "192.0.2.9:80", ""},
		{l.a, "the host", "tcp", "10.77.0.1:22", ""},
		{l.a, "internet", "tcp", "198.51.100.9:80", "out:80 from 192.0.2.1"},
	}
	eventually("at the start", "192.0.2.9")
	l.check("at the start", append(held, question{l.a, "DNS", "udp", "192.0.2.9:53", "out:53 from 192.0.2.1"},
		question{l.a, "not yet a DNS server", "udp", "192.0.2.8:53", ""})...)

	lease := func(want string) {
		t.Helper()
		l.in(l.a, func() {
			client, err := nclient4.New("eth0", nclient4.WithTimeout(time.Second), nclient4.WithRetry(5))
			must(t, err)
			defer client.Close()
			got, err := client.Request(ctx)
			must(t, err)
			if dns := fmt.Sprint(got.ACK.DNS()); dns != want {
				t.Errorf("DHCP gave the DNS servers %s, want %s", dns, want)
			}
			got, err = client.Renew(ctx, got)
			must(t, err)
			if dns := fmt.Sprint(got.ACK.DNS()); dns != want {
				t.Errorf("a renewal gave the DNS servers %s, want %s", dns, want)
			}
		})
	}
	lease("[192.0.2.9]")

	resolver("192.0.2.8")
	eventually("another DNS server", "192.0.2.8", "192.0.2.9")
	lease("[192.0.2.8]")
	l.check("another DNS server", append(held, question{l.a, "the new one", "udp", "192.0.2.8:53", "out:53 from 192.0.2.1"},
		question{l.a, "one guests may still have", "tcp", "192.0.2.9:53", "out:53 from 192.0.2.1"})...)

	must(t, removeFirewall(fwdBridge))
	eventually("rules that were removed", "192.0.2.8", "192.0.2.9")
	l.check("rules that were removed", held...)
	cancel()
	must(t, <-done)

	want := fwdNAT(false, Forward{HostPort: 1, GuestPort: 1}) // no address to send to
	want.block = block
	got, refused, err := installFirewall(want)
	if err != nil || refused == nil || len(got.forwards) != 0 {
		t.Fatalf("installed %+v, refused %v, %v", got, refused, err)
	}
	if ok, err := firewallIntact(got); err != nil || !ok || got.block.empty() {
		t.Errorf("with its ports refused, a network does not block: %+v, %v", got, err)
	}
}
