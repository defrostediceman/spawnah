// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/nftables"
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
		if len(chains) != len(plain)+5 || chains[len(chains)-1].name != "input" {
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
			forgetAll(t)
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

// forgetAll has the kernel forget every connection.
func forgetAll(t *testing.T) {
	t.Helper()
	must(t, netlink.ConntrackTableFlush(netlink.ConntrackTable))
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
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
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
	for i, proto := range []string{"udp", "tcp"} {
		end["the LAN that talks on, over "+proto] = heard(proto, 5006+i, "192.0.2.9:7000")
		end["the host that talks on, over "+proto] = heard(proto, 5008+i, "10.77.0.1:7000")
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
		// Without the host, only what its port was asked by says it is blocked.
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
		install(t, fw)
		host, lan := ask("10.77.0.1:53"), ask("192.0.2.9:53")
		check(fmt.Sprintf("%v: DNS from the host", mode), host, true)
		check(fmt.Sprintf("%v: DNS from the LAN", mode), lan, true)
		fw.dns = []netip.Addr{netip.MustParseAddr("192.0.2.8")}
		install(t, fw)
		check(fmt.Sprintf("%v: DNS from the host, which gives none now", mode), host, false)
		check(fmt.Sprintf("%v: DNS from the LAN, which gives none now", mode), lan, false)

		fw.dns, fw.block = nil, Block{Nets: prefixes("203.0.113.0/24")}
		install(t, fw)
		host = ask("10.77.0.1:22")
		check(fmt.Sprintf("%v: the host", mode), host, true)
		fw.block.Nets = prefixes("203.0.113.0/24", "10.77.0.1/32")
		install(t, fw)
		check(fmt.Sprintf("%v: the host, blocked", mode), host, false)
		fw.block.Nets = prefixes("203.0.113.0/24")
		install(t, fw)
		check(fmt.Sprintf("%v: the host, not blocked any more", mode), host, true)
	}
}

// install puts rules in as the network's daemon does.
func install(t *testing.T, fw firewall) {
	t.Helper()
	got, refused, err := installFirewall(fw)
	must(t, err)
	if refused != nil {
		t.Fatal(refused)
	}
	must(t, cutStale(got))
}

// end is one end of an exchange, which says what it hears from whom.
type end struct {
	hear  func(within time.Duration) (what string, from net.Addr)
	say   func(what string, to net.Addr)
	close func()
	tcp   *net.TCPConn // if it is one
}

func (l *fwdLab) udpEnd(ns netns.NsHandle, addr string) end {
	l.t.Helper()
	return l.packetEnd(ns, "udp4", addr)
}

func (l *fwdLab) packetEnd(ns netns.NsHandle, network, addr string) end {
	l.t.Helper()
	var c net.PacketConn
	l.in(ns, func() {
		var err error
		c, err = net.ListenPacket(network, addr)
		must(l.t, err)
	})
	l.t.Cleanup(func() { _ = c.Close() })
	return end{
		hear: func(within time.Duration) (string, net.Addr) {
			buf := make([]byte, 5000)
			_ = c.SetReadDeadline(time.Now().Add(within))
			n, from, err := c.ReadFrom(buf)
			if err != nil {
				return "", nil
			}
			return string(buf[:n]), from
		},
		say:   func(what string, to net.Addr) { _, _ = c.WriteTo([]byte(what), to) },
		close: func() { _ = c.Close() },
	}
}

// tcpEnds are the two ends of a connection from one address to another, which
// a server at a third accepts.
func (l *fwdLab) tcpEnds(from netns.NsHandle, addr, to string, server netns.NsHandle, at string) (client, accepted end) {
	l.t.Helper()
	of := func(c net.Conn) end {
		l.t.Cleanup(func() { _ = c.Close() })
		return end{
			hear: func(within time.Duration) (string, net.Addr) {
				buf := make([]byte, 64)
				_ = c.SetReadDeadline(time.Now().Add(within))
				n, _ := c.Read(buf)
				return string(buf[:n]), c.RemoteAddr()
			},
			say:   func(what string, _ net.Addr) { _, _ = c.Write([]byte(what)) },
			close: func() { _ = c.Close() },
			tcp:   c.(*net.TCPConn),
		}
	}
	var ln net.Listener
	l.in(server, func() {
		var err error
		ln, err = net.Listen("tcp4", at)
		must(l.t, err)
	})
	defer ln.Close()
	l.in(from, func() {
		local, err := net.ResolveTCPAddr("tcp4", addr)
		must(l.t, err)
		c, err := (&net.Dialer{Timeout: 5 * time.Second, LocalAddr: local}).Dial("tcp4", to)
		must(l.t, err)
		client = of(c)
	})
	c, err := ln.Accept()
	must(l.t, err)
	return client, of(c)
}

// ask says a thing until the other end hears it, as a link may be slow to come
// up, and returns who the other end heard it from.
func ask(t *testing.T, what string, from, to end, addr net.Addr) (seen net.Addr) {
	t.Helper()
	for range 20 {
		from.say(what, addr)
		for got := " "; got != ""; {
			if got, seen = to.hear(500 * time.Millisecond); got == what {
				return seen
			}
		}
	}
	t.Fatalf("%.10q, to %s, does not arrive", what, addr)
	return nil
}

// What the other end of a connection sends just after a change of the rules does
// not open it again from its side, so that the guest could go on. The guest
// sends nothing more to what is blocked then, and hears nothing more from it.
func TestBlockLatePackets(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	l.addAddr(l.host, "out0", "192.0.2.6/24")
	var second netns.NsHandle
	l.in(l.host, func() {
		var err error
		second, err = netns.New()
		must(t, err)
	})
	l.addSecond(second)
	c := netip.MustParseAddr("10.78.0.20")
	// DNS servers behind the host's ports: a guest of the second network's, and
	// the host itself.
	var ports []Forward
	for _, udp := range []bool{true, false} {
		ports = append(ports,
			Forward{HostPort: 9443, UDP: udp, Guest: c, GuestPort: 443},
			Forward{Host: netip.MustParseAddr("192.0.2.7"), HostPort: 53, UDP: udp, Guest: c, GuestPort: 5399},
			Forward{Host: netip.MustParseAddr("192.0.2.6"), HostPort: 53, UDP: udp, Guest: netip.MustParseAddr("10.77.0.1"), GuestPort: 5399})
	}
	must(t, applyFirewall(firewall{bridge: secondBridge, subnet: secondSubnet, mode: NAT, forwards: ports}))

	all := Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.0.0.0/8")}}
	const both, udp, tcp = "udp tcp", "udp", "tcp"
	type step struct {
		block   Block
		dns     string
		reaches bool
	}
	from := 6000
	for _, tc := range []struct {
		name, proto string
		asks        string
		server      netns.NsHandle
		at          string
		steps       []step
	}{
		{"the host, a DNS server given up", both, "10.77.0.1:53", l.host, "10.77.0.1:53",
			[]step{{all, "10.77.0.1", true}, {all, "192.0.2.8", false}}},
		{"a DNS server on the LAN given up", both, "192.0.2.9:53", l.other, "192.0.2.9:53",
			[]step{{all, "192.0.2.9", true}, {all, "192.0.2.8", false}}},
		{"one behind a port of the host's, given up", both, "192.0.2.7:53", second, "10.78.0.20:5399",
			[]step{{all, "192.0.2.7", true}, {all, "192.0.2.8", false}}},
		{"one of the host's behind another port, given up", both, "192.0.2.6:53", l.host, "10.77.0.1:5399",
			[]step{{all, "192.0.2.6", true}, {all, "192.0.2.8", false}}},
		{"the host, asked with no rules, a DNS server and then given up", udp, "10.77.0.1:53", l.host, "10.77.0.1:53",
			[]step{{Block{}, "", true}, {all, "10.77.0.1", true}, {all, "192.0.2.8", false}}},
		{"the LAN, asked with no rules, a DNS server and then given up", udp, "192.0.2.9:53", l.other, "192.0.2.9:53",
			[]step{{Block{}, "", true}, {all, "192.0.2.9", true}, {all, "192.0.2.8", false}}},
		{"one behind a port, asked with no rules, and then given up", udp, "192.0.2.7:53", second, "10.78.0.20:5399",
			[]step{{Block{}, "", true}, {all, "192.0.2.7", true}, {all, "192.0.2.8", false}}},
		{"a port of the host's that leads to another guest", both, "192.0.2.1:9443", second, "10.78.0.20:443",
			[]step{{Block{}, "", true}, {all, "", false}}},
		{"the same with only the host blocked", udp, "192.0.2.1:9443", second, "10.78.0.20:443",
			[]step{{Block{}, "", true}, {Block{Host: true}, "", false}}},
		{"the same with only where it leads blocked", udp, "192.0.2.1:9443", second, "10.78.0.20:443",
			[]step{{Block{}, "", true}, {Block{Nets: all.Nets[1:]}, "", false}}},
		{"the same with only the host's address blocked", udp, "192.0.2.1:9443", second, "10.78.0.20:443",
			[]step{{Block{}, "", true}, {Block{Nets: all.Nets[:1]}, "", false}}},
		{"the LAN", both, "192.0.2.9:5300", l.other, "192.0.2.9:5300",
			[]step{{Block{}, "", true}, {all, "192.0.2.9", false}}},
		{"a DNS server given up, on a LAN that is not blocked", both, "192.0.2.9:53", l.other, "192.0.2.9:53",
			[]step{{Block{Host: true}, "192.0.2.9", true}, {Block{Host: true}, "192.0.2.8", true}}},
		{"one that was given up and is one again", udp, "192.0.2.9:53", l.other, "192.0.2.9:53",
			[]step{{all, "192.0.2.9", true}, {all, "192.0.2.8", false}, {all, "192.0.2.9", true}}},
	} {
		for _, mode := range []Mode{NAT, Routed} {
			for _, proto := range strings.Fields(tc.proto) {
				name := fmt.Sprintf("%v, %s: %s", mode, proto, tc.name)
				from++
				fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode}
				if mode == NAT && proto == "udp" {
					// So what is sent to the port the guest's packets left the
					// host by would be a connection opened to the guest.
					fw.forwards = []Forward{{HostPort: uint16(from), UDP: true, Guest: fwdWeb.Guest, GuestPort: uint16(from)}} //nolint:gosec // it fits
				}
				turn := func(s step) {
					fw.block, fw.dns = s.block, nil
					if s.dns != "" {
						fw.dns = []netip.Addr{netip.MustParseAddr(s.dns)}
					}
					install(t, fw)
				}
				forgetAll(t)
				turn(tc.steps[0])
				addr := fmt.Sprintf("10.77.0.20:%d", from)
				var guest, server end
				if proto == "udp" {
					guest, server = l.udpEnd(l.a, addr), l.udpEnd(tc.server, tc.at)
				} else {
					guest, server = l.tcpEnds(l.a, addr, tc.asks, tc.server, tc.at)
				}
				asks, err := net.ResolveUDPAddr("udp4", tc.asks)
				must(t, err)
				seen := ask(t, "the first", guest, server, asks)
				for i, s := range tc.steps[1:] {
					turn(s)
					server.say("late", seen)
					what := fmt.Sprintf("more %d", i)
					if s.reaches {
						if got, _ := guest.hear(5 * time.Second); got != "late" {
							t.Errorf("%s: step %d: the guest hears %q", name, i+1, got)
						}
						seen = ask(t, what, guest, server, asks)
						continue
					}
					if got, at := guest.hear(100 * time.Millisecond); got != "" {
						t.Errorf("%s: step %d: the guest still hears %q", name, i+1, got)
						guest.say(what, at)
					}
					for range 3 {
						guest.say(what, asks)
					}
					if got, _ := server.hear(200 * time.Millisecond); got != "" {
						t.Errorf("%s: step %d: the guest's %q got through", name, i+1, got)
					}
				}
				guest.close()
				server.close()
			}
		}
	}
}

// brief has the kernel remember connections of a kind for a second.
func brief(t *testing.T, kind string) {
	t.Helper()
	must(t, os.WriteFile("/proc/sys/net/netfilter/nf_conntrack_"+kind, []byte("1\n"), 0o600))
}

// forgotten waits until the kernel has forgotten what came from a port.
func forgotten(t *testing.T, proto uint8, port uint16) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		flows, err := netlink.ConntrackTableList(netlink.ConntrackTable, unix.AF_INET)
		must(t, err)
		if !slices.ContainsFunc(flows, func(f *netlink.ConntrackFlow) bool {
			return f.Forward.Protocol == proto && f.Forward.SrcPort == port
		}) {
			return
		}
	}
	t.Fatal("the kernel does not forget the connection")
}

// checksum is the Internet's, of an even number of bytes.
func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	sum = sum&0xffff + sum>>16
	return ^uint16(sum&0xffff + sum>>16) //nolint:gosec // it fits
}

// reset sends the reset of a guest's connection, and leaves it open there.
func (l *fwdLab) reset(ns netns.NsHandle, c *net.TCPConn) {
	l.t.Helper()
	src, dst := c.LocalAddr().(*net.TCPAddr), c.RemoteAddr().(*net.TCPAddr)
	raw, err := c.SyscallConn()
	must(l.t, err)
	var next [3]int // by queue: what it receives & sends next
	must(l.t, raw.Control(func(fd uintptr) {
		set := func(option, value int) { must(l.t, unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, option, value)) } //nolint:gosec // a file descriptor
		set(unix.TCP_REPAIR, 1)
		for _, queue := range []int{1, 2} {
			set(unix.TCP_REPAIR_QUEUE, queue)
			next[queue], err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_QUEUE_SEQ) //nolint:gosec // a file descriptor
			must(l.t, err)
		}
		set(unix.TCP_REPAIR, -1) // off, and nothing is sent for it
	}))
	b := binary.BigEndian.AppendUint16(nil, uint16(src.Port)) //nolint:gosec // it fits
	b = binary.BigEndian.AppendUint16(b, uint16(dst.Port))    //nolint:gosec // it fits
	b = binary.BigEndian.AppendUint32(b, uint32(next[2]))     //nolint:gosec // it fits
	b = binary.BigEndian.AppendUint32(b, uint32(next[1]))     //nolint:gosec // it fits
	b = append(b, 5<<4, 0x14, 0, 0, 0, 0, 0, 0)               // RST & ACK
	binary.BigEndian.PutUint16(b[16:], checksum(slices.Concat(src.IP.To4(), dst.IP.To4(), []byte{0, unix.IPPROTO_TCP, 0, byte(len(b))}, b)))
	l.in(ns, func() {
		pc, err := net.ListenPacket("ip4:tcp", src.IP.String())
		must(l.t, err)
		defer pc.Close()
		_, err = pc.WriteTo(b, &net.IPAddr{IP: dst.IP})
		must(l.t, err)
	})
}

// A guest ends its blocked connection with a reset, which the kernel sees and
// the other end does not. What that one sends next does not make it one of the
// other end's, on which the guest could go on.
func TestBlockAfterReset(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	must(t, applyFirewall(fwdNAT(false))) // so the kernel keeps track
	brief(t, "tcp_timeout_close")
	all := Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.0.0.0/8")}}
	port := uint16(6500)
	for _, tc := range []struct {
		name   string
		mode   Mode
		server netns.NsHandle
		at     string
		before firewall
	}{
		{"the host", NAT, l.host, "10.77.0.1:7000", firewall{}},
		{"the host", Routed, l.host, "10.77.0.1:7000", firewall{}},
		{"the LAN", Routed, l.other, "192.0.2.9:7000", firewall{}},
		{"the LAN, from a port that is published", NAT, l.other, "192.0.2.9:7000", firewall{}},
		{"a DNS server given up", Routed, l.other, "192.0.2.9:53", firewall{block: all, dns: []netip.Addr{netip.MustParseAddr("192.0.2.9")}}},
	} {
		port++
		fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: tc.mode, block: tc.before.block, dns: tc.before.dns}
		if tc.mode == NAT {
			fw.forwards = []Forward{{HostPort: port, Guest: fwdWeb.Guest, GuestPort: port}}
		}
		install(t, fw)
		guest, server := l.tcpEnds(l.a, fmt.Sprintf("10.77.0.20:%d", port), tc.at, tc.server, tc.at)
		ask(t, "first", guest, server, nil)
		ask(t, "answer", server, guest, nil)
		fw.block, fw.dns = all, []netip.Addr{netip.MustParseAddr("192.0.2.8")}
		install(t, fw)
		l.reset(l.a, guest.tcp)
		forgotten(t, unix.IPPROTO_TCP, port)
		for range 3 {
			server.say("late", nil)
			if got, _ := guest.hear(100 * time.Millisecond); strings.Contains(got, "late") {
				t.Errorf("%v: %s: the guest still hears %q", tc.mode, tc.name, got)
			}
			guest.say("more", nil)
			if got, _ := server.hear(300 * time.Millisecond); strings.Contains(got, "more") {
				t.Errorf("%v: %s: the guest's %q got through", tc.mode, tc.name, got)
			}
		}
		guest.close()
		server.close()
	}
}

// The same with SCTP, whose other end asks from time to time whether the guest
// is there.
func TestBlockAfterAbort(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	must(t, applyFirewall(fwdNAT(false))) // so the kernel keeps track
	if _, err := os.Stat("/proc/sys/net/netfilter/nf_conntrack_sctp_timeout_closed"); err != nil {
		t.Skipf("a kernel that does not keep track of SCTP: %v", err)
	}
	brief(t, "sctp_timeout_closed")
	open := func(ns netns.NsHandle, addr string) (end, *net.IPAddr) {
		return l.packetEnd(ns, "ip4:132", addr), &net.IPAddr{IP: net.ParseIP(addr)}
	}
	const tagGuest, tagServer = 0x11111111, 0x22222222
	const data, initiate, initAck, heartbeat, heartbeatAck, abort, cookieEcho, cookieAck = 0, 1, 2, 4, 5, 6, 10, 11
	port := uint16(6600)
	packet := func(byGuest bool, chunk byte, tag uint32, body ...byte) string {
		src, dst := uint16(7000), port
		if byGuest {
			src, dst = dst, src
		}
		b := binary.BigEndian.AppendUint16(nil, src)
		b = binary.BigEndian.AppendUint16(b, dst)
		b = binary.BigEndian.AppendUint32(b, tag)
		b = append(b, 0, 0, 0, 0, chunk, 0, 0, byte(4+len(body))) //nolint:gosec // it fits
		if chunk == data {
			b[13] = 3 // a whole message
		}
		b = append(b, body...)
		binary.LittleEndian.PutUint32(b[8:], crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)))
		return string(b)
	}
	hello := func(tag uint32) []byte { // the sender's tag, its window, one stream each way, the first number
		return append(binary.BigEndian.AppendUint32(nil, tag), 0, 1, 0, 0, 0, 1, 0, 1, 0, 0, 0, 1)
	}
	message := append([]byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0}, "more"...)
	there := []byte{0, 1, 0, 8, 1, 2, 3, 4}
	for name, tc := range map[string]struct {
		server netns.NsHandle
		at     string
	}{"the host": {l.host, "10.77.0.1"}, "the LAN": {l.other, "192.0.2.9"}} {
		port++
		fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: Routed}
		install(t, fw)
		guest, toGuest := open(l.a, "10.77.0.20")
		server, toServer := open(tc.server, tc.at)
		ask(t, packet(true, initiate, 0, hello(tagGuest)...), guest, server, toServer)
		ask(t, packet(false, initAck, tagGuest, hello(tagServer)...), server, guest, toGuest)
		ask(t, packet(true, cookieEcho, tagServer, 1, 2, 3, 4), guest, server, toServer)
		ask(t, packet(false, cookieAck, tagGuest), server, guest, toGuest)
		ask(t, packet(true, data, tagServer, message...), guest, server, toServer)
		fw.block = Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
		install(t, fw)
		guest.say(packet(true, abort, tagServer), toServer)
		forgotten(t, unix.IPPROTO_SCTP, port)
		for range 3 {
			server.say(packet(false, heartbeat, tagGuest, there...), toGuest)
			if got, _ := guest.hear(100 * time.Millisecond); got != "" {
				t.Errorf("%s: the guest still hears %x", name, got)
			}
			guest.say(packet(true, heartbeatAck, tagServer, there...), toServer)
			guest.say(packet(true, data, tagServer, message...), toServer)
			if got, _ := server.hear(200 * time.Millisecond); got != "" {
				t.Errorf("%s: the guest's %x got through", name, got)
			}
		}
		guest.close()
		server.close()
	}
}

// A guest says that a packet did not arrive, which the kernel takes for a reply
// on the connection the packet was of. It says so only of one opened to it.
func TestBlockForgedErrors(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	guest := l.packetEnd(l.a, "ip4:icmp", "10.77.0.20")
	for _, mode := range []Mode{NAT, Routed} {
		install(t, firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, dns: []netip.Addr{netip.MustParseAddr("192.0.2.9")},
			block: Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.0.0.0/8")}}})
		forgetAll(t)
		for _, tc := range []struct {
			name     string
			from, to netns.NsHandle
			src, dst string
			through  bool
		}{
			{"the host to the guest", l.host, l.a, "10.77.0.1:4001", "10.77.0.20:5555", true},
			{"the host to the LAN", l.host, l.other, "192.0.2.1:4002", "192.0.2.9:5555", false},
			{"the host to a DNS server", l.host, l.other, "192.0.2.1:4003", "192.0.2.9:53", false},
			{"the host to itself, at the gateway", l.host, l.host, "10.77.0.1:4004", "10.77.0.1:5555", false},
			{"the LAN to the host", l.other, l.host, "192.0.2.9:4005", "192.0.2.1:5555", false},
		} {
			src, err := net.ResolveUDPAddr("udp4", tc.src)
			must(t, err)
			dst, err := net.ResolveUDPAddr("udp4", tc.dst)
			must(t, err)
			client, server := l.udpEnd(tc.from, tc.src), l.udpEnd(tc.to, tc.dst)
			ask(t, "asked", client, server, dst)

			hears := l.packetEnd(tc.from, "ip4:icmp", src.IP.String())
			if tc.through {
				ask(t, unreachable(src, dst), guest, hears, &net.IPAddr{IP: src.IP})
			} else {
				guest.say(unreachable(src, dst), &net.IPAddr{IP: src.IP})
				if got, from := hears.hear(300 * time.Millisecond); got != "" {
					t.Errorf("%v: %s: the guest's error %x comes from %v", mode, tc.name, got, from)
				}
				// And of the answer, to the one that was asked.
				hears.close()
				hears = l.packetEnd(tc.to, "ip4:icmp", dst.IP.String())
				guest.say(unreachable(dst, src), &net.IPAddr{IP: dst.IP})
				if got, from := hears.hear(300 * time.Millisecond); got != "" {
					t.Errorf("%v: %s: the guest's error about the answer, %x, comes from %v", mode, tc.name, got, from)
				}
			}
			client.close()
			server.close()
			hears.close()
		}
	}
}

// unreachable is the ICMP error for a UDP packet to a port that nothing is on,
// with the packet's headers and some data.
func unreachable(src, dst *net.UDPAddr) string {
	b := append([]byte{3, 3, 0, 0, 0, 0, 0, 0, 0x45, 0, 0, 32, 0, 0, 0, 0, 64, unix.IPPROTO_UDP, 0, 0}, src.IP.To4()...)
	b = append(b, dst.IP.To4()...)
	b = binary.BigEndian.AppendUint16(b, uint16(src.Port)) //nolint:gosec // it fits
	b = binary.BigEndian.AppendUint16(b, uint16(dst.Port)) //nolint:gosec // it fits
	b = append(b, 0, 12, 0, 0, 'd', 'a', 't', 'a')
	binary.BigEndian.PutUint16(b[2:], checksum(b))
	return string(b)
}

// The host reaches what is behind a guest that is a router. A guest that takes
// the address of another machine gives no answer in its place.
func TestBlockRouterGuest(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	l.addAddr(l.a, "lo", "198.51.100.5/32")
	l.addAddr(l.a, "lo", "192.0.2.9/32")
	l.in(l.host, func() {
		_, behind, err := net.ParseCIDR("198.51.100.0/24")
		must(t, err)
		must(t, netlink.RouteAdd(&netlink.Route{Dst: behind, Gw: net.ParseIP("10.77.0.20")}))
		// Else the kernel itself may drop what comes by another way.
		for _, of := range []string{"all", fwdBridge} {
			must(t, os.WriteFile("/proc/sys/net/ipv4/conf/"+of+"/rp_filter", []byte("0\n"), 0o600))
		}
	})
	l.serveAt(l.a, "behind", "198.51.100.5", 80)
	host, lan, guest := l.udpEnd(l.host, "192.0.2.1:4001"), l.udpEnd(l.other, "192.0.2.9:5555"), l.udpEnd(l.a, "192.0.2.9:5555")
	for _, mode := range []Mode{NAT, Routed} {
		for name, block := range map[string]Block{
			"the host": {Host: true},
			"the LAN":  {Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}},
		} {
			when := fmt.Sprintf("%v, blocking %s", mode, name)
			install(t, firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, block: block})
			forgetAll(t)
			l.check(when, question{l.host, "behind the guest", "tcp", "198.51.100.5:80", "behind:80 from 10.77.0.1"},
				question{l.host, "behind the guest", "udp", "198.51.100.5:80", "behind:80 from 10.77.0.1"})
			seen := ask(t, "asked", host, lan, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 5555})
			guest.say("false", seen)
			if got, from := host.hear(200 * time.Millisecond); got != "" {
				t.Errorf("%s: the host hears %q from %v", when, got, from)
			}
		}
	}
}

// A program of the host's on every address answers what is sent to all from the
// gateway. That is no way to the gateway where it is blocked.
func TestBlockBroadcasts(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	all := l.udpEnd(l.host, "0.0.0.0:7070")
	l.in(l.host, func() {
		br, err := netlink.LinkByName(fwdBridge)
		must(t, err)
		c, err := net.ListenMulticastUDP("udp4", &net.Interface{Index: br.Attrs().Index, Name: fwdBridge}, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 7071})
		must(t, err)
		t.Cleanup(func() { _ = c.Close() })
	})
	gateway := &net.UDPAddr{IP: net.IPv4(10, 77, 0, 1), Port: 7070}
	for _, mode := range []Mode{NAT, Routed} {
		for name, tc := range map[string]struct {
			block   Block
			through bool
		}{
			"the gateway": {Block{Nets: []netip.Prefix{netip.MustParsePrefix("10.77.0.1/32")}}, false},
			"private":     {Block{Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.0.0.0/8")}}, false},
			"the host":    {Block{Host: true}, false},
			"the LAN":     {Block{Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}, true},
		} {
			install(t, firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, block: tc.block})
			forgetAll(t)
			for _, ip := range []net.IP{net.IPv4bcast, net.IPv4(10, 77, 0, 255), net.IPv4(224, 0, 0, 251)} {
				guest := l.udpEnd(l.a, "10.77.0.20:7072")
				what := fmt.Sprintf("%v, blocking %s: %s", mode, name, ip)
				to := &net.UDPAddr{IP: ip, Port: 7070}
				if tc.through {
					all.say("answer", ask(t, what, guest, all, to))
					if got, from := guest.hear(5 * time.Second); got != "answer" || from.String() != gateway.String() {
						t.Errorf("%s: the guest hears %q from %v", what, got, from)
					}
				}
				for _, to := range []net.Addr{to, gateway} {
					if tc.through {
						break
					}
					guest.say(what, to)
					if got, from := all.hear(200 * time.Millisecond); got == what {
						t.Errorf("%s: got through to %v", got, to)
						all.say("answer", from)
					}
				}
				guest.close()
			}
		}
	}
}

// Rules that something else has changed are not the network's any more, also
// if they differ only in the end of a connection they go by.
func TestBlockChangedRules(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: Routed, block: Block{Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}}
	must(t, applyFirewall(fw))
	c, err := nftables.New()
	must(t, err)
	for _, ch := range planFirewall(fw) {
		if ch.name != askedChain {
			continue
		}
		table := &nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(fwdBridge)}
		chain := &nftables.Chain{Name: ch.name, Table: table}
		c.FlushChain(chain)
		for _, r := range ch.rules {
			for _, e := range r {
				if ct, ok := e.(*expr.Ct); ok {
					ct.Direction = ctReply << 24
				}
			}
			c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: r})
		}
	}
	for _, want := range []bool{true, false} {
		if ok, err := firewallIntact(fw); err != nil || ok != want {
			t.Errorf("intact %v, %v, want %v", ok, err, want)
		}
		must(t, c.Flush())
	}
}

// What is opened to a guest it replies to, whatever is blocked and from
// whatever port, and an error about what it may reach comes back to it.
func TestBlockReplies(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	l.addAddr(l.other, "eth0", "198.51.100.9/24")
	l.in(l.other, func() { must(t, os.WriteFile(ipForwardPath, []byte("1\n"), 0o600)) })
	l.in(l.host, func() {
		_, internet, err := net.ParseCIDR("198.51.100.0/24")
		must(t, err)
		must(t, netlink.RouteAdd(&netlink.Route{Dst: internet, Gw: net.ParseIP("192.0.2.9")}))
	})
	block := Block{Host: true, Nets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("10.0.0.0/8")}}
	published := Forward{HostPort: 5353, UDP: true, Guest: fwdWeb.Guest, GuestPort: 5400}
	big := strings.Repeat("x", 4000) // in fragments
	for _, mode := range []Mode{NAT, Routed} {
		fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: mode, block: block}
		direct := "10.77.0.20:5400"
		outside := direct
		if mode == NAT {
			fw.forwards = []Forward{published}
			outside = "192.0.2.1:5353"
		}
		forgetAll(t)
		install(t, fw)
		guest := l.udpEnd(l.a, direct)
		for _, q := range []struct {
			name     string
			ns       netns.NsHandle
			from, to string
		}{
			{"the host", l.host, "10.77.0.1:5301", direct},
			{"the host, from port 53", l.host, "10.77.0.1:53", direct},
			{"the LAN", l.other, "192.0.2.9:5301", outside},
			{"the LAN, from port 53", l.other, "192.0.2.9:53", outside},
			{"the internet, from port 53", l.other, "198.51.100.9:53", outside},
			{"the host, by its own port", l.host, "10.77.0.1:5302", outside},
		} {
			name := fmt.Sprintf("%v: %s", mode, q.name)
			client := l.udpEnd(q.ns, q.from)
			to, err := net.ResolveUDPAddr("udp4", q.to)
			must(t, err)
			seen := ask(t, big, client, guest, to)
			for range 2 {
				guest.say(big, seen)
				if got, _ := client.hear(5 * time.Second); got != big {
					t.Errorf("%s: %d bytes of the guest's reply arrive", name, len(got))
				}
				install(t, fw) // and it goes on
			}
			client.close()
		}
		guest.close()

		for _, q := range []struct {
			name string
			ns   netns.NsHandle
			to   string
			ttl  int
			want byte // the ICMP type that comes back, or 255 for none
		}{
			{"the host pings the guest", l.host, "10.77.0.20", 64, 0},
			{"the guest pings the internet", l.a, "198.51.100.9", 64, 0},
			{"the guest pings the host", l.a, "10.77.0.1", 64, 255},
			{"the guest pings the LAN", l.a, "192.0.2.9", 64, 255},
			// From the LAN's router, which is blocked.
			{"the guest is told its packet went too far", l.a, "198.51.100.77", 2, 11},
		} {
			if got := l.ping(q.ns, q.to, q.ttl, q.want != 255); got != q.want {
				t.Errorf("%v: %s: ICMP type %d comes back, want %d", mode, q.name, got, q.want)
			}
		}
		if mode == Routed {
			if got := l.ping(l.other, "10.77.0.20", 64, true); got != 0 {
				t.Errorf("the LAN pings the guest: ICMP type %d comes back", got)
			}
		}
	}
}

// ping sends an echo request and returns the type of the ICMP message that
// comes back, 255 for none. It tries for longer if there is to be one.
func (l *fwdLab) ping(ns netns.NsHandle, to string, ttl int, answered bool) byte {
	l.t.Helper()
	var c net.PacketConn
	l.in(ns, func() {
		var err error
		c, err = net.ListenPacket("ip4:icmp", "0.0.0.0")
		must(l.t, err)
	})
	defer c.Close()
	raw, err := c.(*net.IPConn).SyscallConn()
	must(l.t, err)
	must(l.t, raw.Control(func(fd uintptr) {
		must(l.t, unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TTL, ttl)) //nolint:gosec // a file descriptor
	}))
	tries := 2
	if answered {
		tries = 20
	}
	for range tries {
		_, _ = c.WriteTo([]byte{8, 0, 0xf7, 0xff, 0, 0, 0, 0}, &net.IPAddr{IP: net.ParseIP(to)})
		buf := make([]byte, 200)
		for end := time.Now().Add(200 * time.Millisecond); ; {
			_ = c.SetReadDeadline(end)
			n, _, err := c.ReadFrom(buf)
			if err != nil {
				break
			}
			if n > 0 && buf[0] != 8 {
				return buf[0]
			}
		}
	}
	return 255
}

// The rules of spawnah 0.20 give way to these, all of them, and what they had
// blocked is not opened again.
func TestBlockTakesOver(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	lan := netip.MustParsePrefix("192.0.2.0/24")
	fw := firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: Routed, block: Block{Host: true, Nets: []netip.Prefix{lan}},
		dns: []netip.Addr{netip.MustParseAddr("192.0.2.9")}}
	// The kernel keeps track of no connection until some rules need it to.
	must(t, applyFirewall(firewall{bridge: secondBridge, subnet: secondSubnet, mode: NAT}))
	install(t, firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: Routed})
	blocked, dns := l.udpEnd(l.other, "192.0.2.9:5300"), l.udpEnd(l.other, "192.0.2.9:53")
	guest := l.udpEnd(l.a, "10.77.0.20:6000")
	toBlocked, toDNS := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 5300}, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 53}
	seen := ask(t, "before", guest, blocked, toBlocked)

	// They noted where a connection was opened to in a chain of their own, as
	// conntrack labels.
	c, err := nftables.New()
	must(t, err)
	table := &nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(fwdBridge)}
	add := func(name string, hook *nftables.ChainHook, prio *nftables.ChainPriority, rules ...[]expr.Any) {
		chain := c.AddChain(&nftables.Chain{Name: name, Table: table, Type: nftables.ChainTypeFilter, Hooknum: hook, Priority: prio})
		c.FlushChain(chain)
		for _, r := range rules {
			c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: r})
		}
	}
	label := func(value byte) []expr.Any {
		return []expr.Any{
			&expr.Immediate{Register: 1, Data: append(make([]byte, 15), value)},
			&expr.Ct{Register: 1, SourceRegister: true, Key: expr.CtKeyLABELS},
		}
	}
	fromGuest := matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, fwdBridge)
	add("opened", nftables.ChainHookPrerouting, nftables.ChainPriorityMangle,
		rule(fromGuest, to(fw.dns[0], 53, true), label(0x80)), rule(fromGuest, addrIn(destAddr, expr.CmpOpEq, lan), label(0x40)))
	add("forward", nftables.ChainHookForward, nftables.ChainPriorityFilter,
		rule(fromGuest, to(fw.dns[0], 53, true), verdict(expr.VerdictAccept, "")),
		rule(fromGuest, addrIn(destAddr, expr.CmpOpEq, lan), verdict(expr.VerdictDrop, "")))
	must(t, c.Flush())
	seenDNS := ask(t, "during", guest, dns, toDNS)

	install(t, fw)
	if ok, err := firewallIntact(fw); err != nil || !ok {
		t.Errorf("something is left of the old rules: intact %v, %v", ok, err)
	}
	blocked.say("late", seen)
	guest.say("more", toBlocked)
	if got, _ := blocked.hear(300 * time.Millisecond); got != "" {
		t.Errorf("the guest's %q got through to what was blocked", got)
	}
	dns.say("answer", seenDNS)
	if got, _ := guest.hear(5 * time.Second); got != "answer" {
		t.Errorf("the guest hears %q of the DNS server", got)
	}
	ask(t, "after", guest, dns, toDNS)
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
	// Each lease is written out to the disk, for which the daemon's loop waits:
	// on one that is busy, for longer than this test does.
	must(t, unix.Mount("tmpfs", dir, "tmpfs", 0, ""))
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) })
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
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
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
