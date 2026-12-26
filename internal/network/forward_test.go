// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/config"
)

var (
	fwdSubnet = netip.MustParsePrefix("10.77.0.0/24")
	fwdWeb    = Forward{HostPort: 8443, Guest: netip.MustParseAddr("10.77.0.20"), GuestPort: 443}
	fwdDNS    = Forward{Host: netip.MustParseAddr("192.0.2.7"), HostPort: 5353, UDP: true, Guest: netip.MustParseAddr("10.77.0.20"), GuestPort: 53}
)

// fwdNAT is what the lab's network has its rules from.
func fwdNAT(apart bool, forwards ...Forward) firewall {
	return firewall{bridge: fwdBridge, subnet: fwdSubnet, mode: NAT, apart: apart, forwards: forwards}
}

// The ports' accepts come after what keeps guests apart and before the drop,
// and only a nat network with ports has the chains that send them on.
func TestForwardRules(t *testing.T) {
	fw := firewall{bridge: "sp-x", subnet: fwdSubnet, mode: NAT, apart: true}
	plain := planFirewall(fw)
	fw.forwards = []Forward{fwdWeb, fwdDNS}
	chains := planFirewall(fw)
	if len(plain) != 2 || len(chains) != 4 {
		t.Fatalf("%d chains with no ports, %d with", len(plain), len(chains))
	}
	was, now := plain[0].rules, chains[0].rules
	if len(now) != len(was)+2 {
		t.Fatalf("%d forward rules with 2 ports, %d without", len(now), len(was))
	}
	for i, r := range [][]expr.Any{was[0], was[1], fwdWeb.accept("sp-x"), fwdDNS.accept("sp-x"), was[2]} {
		if exprText(now[i]) != exprText(r) {
			t.Errorf("forward rule %d is %s, want %s", i, exprText(now[i]), exprText(r))
		}
	}
	for _, mode := range []Mode{Routed, Isolated, Switch} {
		fw := firewall{bridge: "sp-x", subnet: fwdSubnet, mode: mode}
		want := planFirewall(fw)
		fw.forwards = []Forward{fwdWeb}
		if got := planFirewall(fw); len(got) != len(want) || len(got[0].rules) != len(want[0].rules) {
			t.Errorf("%v: a port changes its rules", mode)
		}
	}
	// A rule that sends a port elsewhere is another rule.
	other := fwdWeb
	other.GuestPort = 22
	a, _ := fwdWeb.dnat("sp-x")
	b, _ := other.dnat("sp-x")
	if exprText(a) == exprText(b) {
		t.Error("a changed guest port is not seen")
	}
}

// inNamespaces runs the test again as root of its own user, network and
// mount namespaces, where it may do as it likes without touching the host.
func inNamespaces(t *testing.T) (child bool) {
	t.Helper()
	const marker = "SPAWNAH_TEST_NAMESPACES"
	if os.Getenv(marker) == "1" {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v") //nolint:gosec // this test itself
	cmd.Env = append(os.Environ(), marker+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	if _, ran := err.(*exec.ExitError); err != nil && !ran {
		t.Skipf("no namespaces of its own here: %v", err)
	}
	t.Logf("%s", out)
	if strings.Contains(string(out), "--- SKIP") {
		t.Skip("not in this kind of container")
	}
	if err != nil {
		t.Fatal(err)
	}
	return false
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fwdLab is a host with two guests on a bridge, on 10.77.0.0/24, and a
// machine outside, at 192.0.2.9 on the network the host is on. Each guest and
// the host answer with their name on the ports of theirs.
type fwdLab struct {
	t                 *testing.T
	host, a, b, other netns.NsHandle
}

const (
	fwdBridge    = "sp-fwdtest"
	secondBridge = "sp-fwdtwo"
)

var secondSubnet = netip.MustParsePrefix("10.78.0.0/24")

func (l *fwdLab) in(ns netns.NsHandle, f func()) {
	l.t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	must(l.t, netns.Set(ns))
	defer func() { must(l.t, netns.Set(l.host)) }()
	f()
}

func newFwdLab(t *testing.T) *fwdLab {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := os.WriteFile(ipForwardPath, []byte("1\n"), 0o600); err != nil {
		t.Skipf("the network's settings cannot be changed here: %v", err)
	}
	l := &fwdLab{t: t}
	var err error
	l.host, err = netns.Get()
	must(t, err)
	for _, ns := range []*netns.NsHandle{&l.a, &l.b, &l.other} {
		*ns, err = netns.New()
		must(t, err)
		must(t, netns.Set(l.host))
	}
	up := func(name, addr, gw string) {
		t.Helper()
		link, err := netlink.LinkByName(name)
		must(t, err)
		if addr != "" {
			a, err := netlink.ParseAddr(addr)
			must(t, err)
			must(t, netlink.AddrAdd(link, a))
		}
		must(t, netlink.LinkSetUp(link))
		if gw != "" {
			must(t, netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gw)}))
		}
	}
	veth := func(name string, ns netns.NsHandle, addr, gw string) {
		t.Helper()
		v := &netlink.Veth{LinkAttrs: netlink.NewLinkAttrs(), PeerName: "eth0", PeerNamespace: netlink.NsFd(ns)}
		v.Name = name
		must(t, netlink.LinkAdd(v))
		l.in(ns, func() { up("lo", "", ""); up("eth0", addr, gw) })
	}
	up("lo", "", "")
	attrs := netlink.NewLinkAttrs()
	attrs.Name = fwdBridge
	must(t, netlink.LinkAdd(&netlink.Bridge{LinkAttrs: attrs}))
	up(fwdBridge, "10.77.0.1/24", "")
	veth("vt-a", l.a, "10.77.0.20/24", "10.77.0.1")
	veth("vt-b", l.b, "10.77.0.30/24", "10.77.0.1")
	br, err := netlink.LinkByName(fwdBridge)
	must(t, err)
	for _, port := range []string{"vt-a", "vt-b"} {
		link, err := netlink.LinkByName(port)
		must(t, err)
		must(t, netlink.LinkSetMaster(link, br))
		up(port, "", "")
	}
	// The host has two addresses on the outside's network, whose machine
	// sends what is for the guests by way of it.
	veth("out0", l.other, "192.0.2.9/24", "192.0.2.1")
	up("out0", "192.0.2.1/24", "")
	up("out0", "192.0.2.7/24", "")

	l.serve(l.a, "a", 443, 22, 53)
	l.serve(l.b, "b", 443)
	l.serve(l.host, "host", 22, 8443)
	return l
}

// addSecond puts ns on a second network of the host's, at 10.78.0.20.
func (l *fwdLab) addSecond(ns netns.NsHandle) {
	t := l.t
	t.Helper()
	l.in(l.host, func() {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = secondBridge
		br := &netlink.Bridge{LinkAttrs: attrs}
		must(t, netlink.LinkAdd(br))
		a, err := netlink.ParseAddr("10.78.0.1/24")
		must(t, err)
		must(t, netlink.AddrAdd(br, a))
		must(t, netlink.LinkSetUp(br))
		v := &netlink.Veth{LinkAttrs: netlink.NewLinkAttrs(), PeerName: "eth1", PeerNamespace: netlink.NsFd(ns)}
		v.Name = "vt-c"
		must(t, netlink.LinkAdd(v))
		must(t, netlink.LinkSetMaster(v, br))
		must(t, netlink.LinkSetUp(v))
	})
	l.in(ns, func() {
		eth1, err := netlink.LinkByName("eth1")
		must(t, err)
		a, err := netlink.ParseAddr("10.78.0.20/24")
		must(t, err)
		must(t, netlink.AddrAdd(eth1, a))
		must(t, netlink.LinkSetUp(eth1))
		must(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth1.Attrs().Index, Gw: net.ParseIP("10.78.0.1")}))
	})
}

// serve answers each connection and datagram to the ports with the name and
// who it is from.
func (l *fwdLab) serve(ns netns.NsHandle, name string, ports ...int) {
	l.t.Helper()
	l.serveAt(ns, name, "", ports...)
}

func (l *fwdLab) serveAt(ns netns.NsHandle, name, addr string, ports ...int) {
	l.t.Helper()
	l.in(ns, func() {
		for _, p := range ports {
			tcp, err := net.Listen("tcp4", fmt.Sprintf("%s:%d", addr, p))
			must(l.t, err)
			go func() {
				for {
					c, err := tcp.Accept()
					if err != nil {
						return
					}
					from, _, _ := net.SplitHostPort(c.RemoteAddr().String())
					_, _ = fmt.Fprintf(c, "%s:%d from %s", name, p, from)
					_ = c.Close()
				}
			}()
			udp, err := net.ListenPacket("udp4", fmt.Sprintf("%s:%d", addr, p))
			must(l.t, err)
			go func() {
				buf := make([]byte, 16)
				for {
					_, addr, err := udp.ReadFrom(buf)
					if err != nil {
						return
					}
					from, _, _ := net.SplitHostPort(addr.String())
					_, _ = udp.WriteTo(fmt.Appendf(nil, "%s:%d from %s", name, p, from), addr)
				}
			}()
		}
	})
}

// ask is what answers at an address from a namespace, or "" for nothing.
func (l *fwdLab) ask(ns netns.NsHandle, proto, addr string) (answer string) {
	l.t.Helper()
	l.in(ns, func() {
		c, err := net.DialTimeout(proto+"4", addr, 400*time.Millisecond)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(400 * time.Millisecond))
		if proto == "tcp" {
			out, _ := io.ReadAll(c)
			answer = string(out)
			return
		}
		_, _ = c.Write([]byte("?"))
		buf := make([]byte, 64)
		n, _ := c.Read(buf)
		answer = string(buf[:n])
	})
	return answer
}

type question struct {
	from              netns.NsHandle
	what, proto, addr string
	want              string
}

func (l *fwdLab) check(when string, questions ...question) {
	l.t.Helper()
	var asked sync.WaitGroup
	for _, q := range questions {
		asked.Go(func() {
			got := l.ask(q.from, q.proto, q.addr)
			// A link may be slow to come up on a busy machine.
			for end := time.Now().Add(5 * time.Second); got == "" && q.want != "" && time.Now().Before(end); {
				got = l.ask(q.from, q.proto, q.addr)
			}
			if got != q.want {
				l.t.Errorf("%s: %s, %s to %s: answered %q, want %q", when, q.what, q.proto, q.addr, got, q.want)
			}
		})
	}
	asked.Wait()
}

// A published port reaches the guest from outside and from the host, and
// nothing else of the guest's, or of another's, is reached from outside.
func TestForwardConnections(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	for _, apart := range []bool{false, true} {
		between := "a:443 from 10.77.0.30"
		if apart {
			between = ""
		}
		must(t, applyGuard(fwdBridge, nil, apart))
		must(t, applyFirewall(fwdNAT(apart)))
		if ok, err := firewallIntact(fwdNAT(apart)); err != nil || !ok {
			t.Fatalf("intact with no ports: %v %v", ok, err)
		}
		l.check("no ports",
			question{l.other, "outside", "tcp", "192.0.2.1:8443", "host:8443 from 192.0.2.9"},
			question{l.other, "outside", "tcp", "10.77.0.20:443", ""},
			question{l.b, "the other guest", "tcp", "10.77.0.20:443", between})

		must(t, applyFirewall(fwdNAT(apart, fwdWeb, fwdDNS)))
		if ok, err := firewallIntact(fwdNAT(apart, fwdWeb, fwdDNS)); err != nil || !ok {
			t.Fatalf("the kernel's rules are not the ones asked for: %v %v", ok, err)
		}
		l.check(fmt.Sprintf("apart %v", apart),
			question{l.other, "outside", "tcp", "192.0.2.1:8443", "a:443 from 192.0.2.9"},
			question{l.other, "outside", "tcp", "192.0.2.7:8443", "a:443 from 192.0.2.9"},
			question{l.other, "outside, the port on one address", "udp", "192.0.2.7:5353", "a:53 from 192.0.2.9"},
			question{l.other, "outside, on the other address", "udp", "192.0.2.1:5353", ""},
			question{l.other, "outside, by the other protocol", "tcp", "192.0.2.7:5353", ""},
			question{l.other, "outside, by the other protocol", "udp", "192.0.2.1:8443", "host:8443 from 192.0.2.9"},
			question{l.other, "outside, the guest's own address", "tcp", "10.77.0.20:443", ""},
			question{l.other, "outside, another port of the guest's", "tcp", "10.77.0.20:22", ""},
			question{l.other, "outside, the port's number at the guest", "tcp", "10.77.0.20:8443", ""},
			question{l.other, "outside, another guest", "tcp", "10.77.0.30:443", ""},
			question{l.other, "outside, another port of the host's", "tcp", "192.0.2.1:22", "host:22 from 192.0.2.9"},
			question{l.host, "the host", "tcp", "192.0.2.1:8443", "a:443 from 192.0.2.1"},
			question{l.host, "the host", "tcp", "10.77.0.1:8443", "a:443 from 10.77.0.1"},
			question{l.host, "the host", "udp", "192.0.2.7:5353", "a:53 from 192.0.2.1"},
			question{l.host, "the host, loopback", "tcp", "127.0.0.1:8443", "host:8443 from 127.0.0.1"},
			question{l.b, "the other guest, by the host", "tcp", "192.0.2.1:8443", "host:8443 from 10.77.0.30"},
			question{l.b, "the other guest, by the gateway", "tcp", "10.77.0.1:8443", "host:8443 from 10.77.0.30"},
			question{l.b, "the other guest, directly", "tcp", "10.77.0.20:443", between},
		)
	}

	// A connection made by a port goes on when the port is taken away.
	echo := Forward{HostPort: 7007, Guest: fwdWeb.Guest, GuestPort: 7}
	must(t, applyFirewall(fwdNAT(true, fwdWeb, fwdDNS, echo)))
	var ln net.Listener
	l.in(l.a, func() {
		var err error
		ln, err = net.Listen("tcp4", ":7")
		must(t, err)
	})
	go func() {
		if c, err := ln.Accept(); err == nil {
			_, _ = io.Copy(c, c)
		}
	}()
	l.in(l.other, func() {
		c, err := net.DialTimeout("tcp4", "192.0.2.1:7007", 2*time.Second)
		must(t, err)
		defer c.Close()
		buf := make([]byte, 1)
		for range 2 {
			must(t, c.SetDeadline(time.Now().Add(2*time.Second)))
			_, err = c.Write([]byte("x"))
			must(t, err)
			_, err = io.ReadFull(c, buf)
			must(t, err)
			// The rules are those of the thread's namespace: the host's.
			must(t, netns.Set(l.host))
			must(t, applyFirewall(fwdNAT(true, fwdWeb, fwdDNS)))
			must(t, netns.Set(l.other))
		}
	})
	l.check("a port taken away", question{l.other, "outside", "tcp", "192.0.2.1:7007", ""})

	// A guest of another network reaches a published port as the outside does,
	// from an address of the host's, unless its own network lets nothing out.
	l.in(l.b, func() {
		eth0, err := netlink.LinkByName("eth0")
		must(t, err)
		must(t, netlink.LinkSetDown(eth0))
	})
	l.addSecond(l.b)
	for mode, want := range map[Mode]string{NAT: "a:443 from 10.77.0.1", Isolated: ""} {
		must(t, applyFirewall(firewall{bridge: secondBridge, subnet: secondSubnet, mode: mode}))
		l.check(fmt.Sprintf("a guest of another network, %v", mode), question{l.b, "it", "tcp", "192.0.2.1:8443", want},
			question{l.b, "it", "tcp", "10.77.0.20:443", ""})
	}

	// Another tool's DNAT to another port of the guest's stays shut out.
	c, err := nftables.New()
	must(t, err)
	table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "other"})
	chain := c.AddChain(&nftables.Chain{Name: "pre", Table: table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest})
	ssh := fwdWeb
	ssh.HostPort, ssh.GuestPort = 2222, 22
	pre, _ := ssh.dnat(fwdBridge)
	c.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: pre})
	must(t, c.Flush())
	l.check("another tool's DNAT", question{l.other, "outside", "tcp", "192.0.2.1:2222", ""},
		question{l.other, "outside", "tcp", "192.0.2.1:8443", "a:443 from 192.0.2.9"})

	// The check sees ports that are missing, others and gone.
	for what, list := range map[string][]Forward{"none": nil, "one": {fwdWeb}, "another": {fwdWeb, ssh}, "another order": {fwdDNS, fwdWeb}} {
		if ok, err := firewallIntact(fwdNAT(true, list...)); err != nil || ok {
			t.Errorf("rules of other ports count as intact: %s: %v %v", what, ok, err)
		}
	}
	if missing, err := missingForwards(fwdBridge, []Forward{fwdWeb, ssh}); err != nil || len(missing) != 1 || missing[0] != ssh {
		t.Errorf("missing %v, %v", missing, err)
	}
	must(t, removeFirewall(fwdBridge))
	if missing, err := missingForwards(fwdBridge, []Forward{fwdWeb}); err != nil || len(missing) != 1 {
		t.Errorf("with no table: missing %v, %v", missing, err)
	}
}

// Of the flows there are, only UDP ones to a published port of the host's that
// go elsewhere than to its guest are stale.
func TestStaleFlows(t *testing.T) {
	syslog := fwdDNS
	syslog.Host, syslog.HostPort = netip.Addr{}, 514
	fw := fwdNAT(false, fwdWeb, fwdDNS, syslog)
	own := []netip.Addr{netip.MustParseAddr("192.0.2.1"), fwdDNS.Host, netip.MustParseAddr("10.77.0.1")}
	const out, lan, one, guest, other = "192.0.2.9", "192.0.2.1", "192.0.2.7", "10.77.0.20", "10.77.0.30"
	for _, tc := range []struct {
		name        string
		proto       uint8
		from, asked string
		port        uint16
		got         string
		gotPort     uint16
		stale       bool
	}{
		{"from before the port was published", unix.IPPROTO_UDP, out, lan, 514, lan, 514, true},
		{"to the guest", unix.IPPROTO_UDP, out, lan, 514, guest, 53, false},
		{"to the guest that had it", unix.IPPROTO_UDP, out, lan, 514, other, 53, true},
		{"to the port it led to", unix.IPPROTO_UDP, out, lan, 514, guest, 54, true},
		{"from the host itself", unix.IPPROTO_UDP, lan, lan, 514, lan, 514, true},
		{"from the host's address on the bridge", unix.IPPROTO_UDP, "10.77.0.1", lan, 514, lan, 514, true},
		{"to the host's loopback address", unix.IPPROTO_UDP, "127.0.0.1", "127.0.0.1", 514, "127.0.0.1", 514, false},
		{"from another guest, which the host answers", unix.IPPROTO_UDP, other, "10.77.0.1", 514, "10.77.0.1", 514, false},
		{"TCP", unix.IPPROTO_TCP, out, lan, 8443, lan, 8443, false},
		{"UDP to the number of a TCP port", unix.IPPROTO_UDP, out, lan, 8443, lan, 8443, false},
		{"by a port no longer published", unix.IPPROTO_UDP, out, lan, 515, guest, 53, false},
		{"on the port's one address", unix.IPPROTO_UDP, out, one, 5353, one, 5353, true},
		{"on another address than the port's", unix.IPPROTO_UDP, out, lan, 5353, lan, 5353, false},
		{"a guest's to the same port elsewhere", unix.IPPROTO_UDP, guest, out, 514, out, 514, false},
		{"passing through to the same port elsewhere", unix.IPPROTO_UDP, "10.78.0.20", out, 514, out, 514, false},
		{"from a guest of another network", unix.IPPROTO_UDP, "10.78.0.20", lan, 514, lan, 514, false},
	} {
		f := &netlink.ConntrackFlow{
			Forward: netlink.IPTuple{Protocol: tc.proto, SrcIP: net.ParseIP(tc.from), DstIP: net.ParseIP(tc.asked), SrcPort: 5140, DstPort: tc.port},
			Reverse: netlink.IPTuple{Protocol: tc.proto, SrcIP: net.ParseIP(tc.got), DstIP: net.ParseIP(tc.from), SrcPort: tc.gotPort, DstPort: 5140},
		}
		if got := flowFilter(func(f flow) bool { return fw.stale(f, own, []netip.Prefix{fwdSubnet, secondSubnet}) }).MatchConntrackFlow(f); got != tc.stale {
			t.Errorf("%s: stale %v, want %v", tc.name, got, tc.stale)
		}
	}
}

// What a guest of another network sent to a port goes to the guest it is then
// published for. If that network blocks something, it stays where it was, so
// that nothing is opened to the guest.
func TestForwardsSecondNetwork(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	var second netns.NsHandle
	l.in(l.host, func() {
		var err error
		second, err = netns.New()
		must(t, err)
	})
	l.addSecond(second)
	fw := firewall{bridge: secondBridge, subnet: secondSubnet, mode: NAT}
	install(t, fw)
	to := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5555}
	host, guest, web := l.udpEnd(l.host, to.String()), l.udpEnd(second, "10.78.0.20:6000"), l.udpEnd(l.a, "10.77.0.20:5555")
	ask(t, "before", guest, host, to)
	publish := fwdNAT(false, Forward{HostPort: 5555, UDP: true, Guest: fwdWeb.Guest, GuestPort: 5555})
	install(t, publish)
	ask(t, "published", guest, web, to)

	must(t, removeFirewall(fwdBridge))
	forgetAll(t)
	seen := ask(t, "again", guest, host, to)
	fw.block = Block{Host: true}
	install(t, fw)
	install(t, publish)
	host.say("late", seen)
	if got, from := guest.hear(200 * time.Millisecond); got != "" {
		t.Errorf("the guest hears %q from %v", got, from)
	}
	guest.say("more", to)
	if got, _ := host.hear(200 * time.Millisecond); got != "" {
		t.Errorf("the guest's %q gets through", got)
	}
}

// sender asks an address over UDP, each time from the same port.
func (l *fwdLab) sender(ns netns.NsHandle, from int, addr string) (ask func() string) {
	l.t.Helper()
	var c net.Conn
	l.in(ns, func() {
		var err error
		c, err = (&net.Dialer{LocalAddr: &net.UDPAddr{Port: from}}).Dial("udp4", addr)
		must(l.t, err)
	})
	l.t.Cleanup(func() { _ = c.Close() })
	return func() string {
		// Long enough that no answer is still on its way at the next question.
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("?"))
		buf := make([]byte, 64)
		n, _ := c.Read(buf)
		return string(buf[:n])
	}
}

// echo makes a TCP connection from outside to a port of the host's, and returns
// a check that it goes on.
func (l *fwdLab) echo(addr string) (check func(when string)) {
	l.t.Helper()
	var ln net.Listener
	l.in(l.host, func() {
		var err error
		ln, err = net.Listen("tcp4", addr)
		must(l.t, err)
	})
	go func() {
		if c, err := ln.Accept(); err == nil {
			_, _ = io.Copy(c, c)
		}
	}()
	var c net.Conn
	l.in(l.other, func() {
		var err error
		c, err = net.DialTimeout("tcp4", addr, 2*time.Second)
		must(l.t, err)
	})
	l.t.Cleanup(func() { _ = c.Close(); _ = ln.Close() })
	return func(when string) {
		l.t.Helper()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, err := c.Write([]byte("x"))
		if err == nil {
			_, err = io.ReadFull(c, make([]byte, 1))
		}
		if err != nil {
			l.t.Errorf("a connection %s: %v", when, err)
		}
	}
}

// The network's daemon takes a guest's ports up as they are added, changed
// and removed, and puts their rules back.
func TestForwardsFollowGuests(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	// The bridge's settings are in /sys, of this network namespace's own.
	if err := unix.Mount("sysfs", "/sys", "sysfs", 0, ""); err != nil {
		t.Skipf("no /sys of its own here: %v", err)
	}
	l := newFwdLab(t)
	dir := t.TempDir()
	forwardDir, bridgeLockDir = filepath.Join(dir, "forward"), dir

	const viaHost, viaGuest = "host:8443 from 192.0.2.9", "a:443 from 192.0.2.9"
	// The kernel keeps track of no connection until some rules need it to.
	must(t, applyFirewall(fwdNAT(false)))
	done := make(chan error, 1)
	answers := func(what string, ask func() string, want string) {
		t.Helper()
		got := ""
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if got = ask(); got == want {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("%s: the network ended: %v", what, err)
			default:
			}
		}
		t.Fatalf("%s: answered %q, want %q", what, got, want)
	}
	early := l.sender(l.other, 5141, "192.0.2.1:22")
	answers("before the start", early, "host:22 from 192.0.2.9")
	var guests atomic.Pointer[[]Guest]
	guests.Store(&[]Guest{{Port: "vt-a", Forwards: []Forward{fwdWeb, {HostPort: 22, UDP: true, Guest: fwdWeb.Guest, GuestPort: 22}}}})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		done <- Run(ctx, Config{Bridge: fwdBridge, Subnet: fwdSubnet, Mode: NAT, LeaseFile: filepath.Join(dir, "leases.json"), Logf: t.Logf,
			Guests: func() ([]Guest, error) { return *guests.Load(), nil }})
	}()
	eventually := func(what string, q question) {
		t.Helper()
		answers(fmt.Sprintf("%s: %s to %s", what, q.proto, q.addr), func() string { return l.ask(q.from, q.proto, q.addr) }, q.want)
	}
	eventually("at the start", question{l.other, "", "tcp", "192.0.2.1:8443", viaGuest})
	// A sender asks nothing until its flow is forgotten, well before that would
	// end by itself: an answer just after would keep it where it was.
	forgotten(t, unix.IPPROTO_UDP, 5141)
	answers("a sender from before the start", early, "a:22 from 192.0.2.9")

	// One that sends on from the same port follows it too, as it is published,
	// given to another guest and taken away; a TCP connection is left alone.
	steady := l.sender(l.other, 5140, "192.0.2.1:8443")
	answers("a port not yet published", steady, viaHost)
	held := l.echo("192.0.2.1:7007")
	held("made")
	udp, tcp := fwdWeb, fwdWeb
	udp.UDP, tcp.HostPort = true, 7007
	guests.Store(&[]Guest{{Port: "vt-a", Forwards: []Forward{fwdWeb, tcp, udp}}})
	forgotten(t, unix.IPPROTO_UDP, 5140)
	answers("a port published", steady, viaGuest)
	eventually("a port published", question{l.other, "", "tcp", "192.0.2.1:7007", viaGuest})
	held("before its port was published")
	const viaOther = "b:443 from 192.0.2.9"
	udp.Guest = netip.MustParseAddr("10.77.0.30")
	guests.Store(&[]Guest{{Port: "vt-a", Forwards: []Forward{fwdWeb, tcp}}, {Port: "vt-b", Forwards: []Forward{udp}}})
	forgotten(t, unix.IPPROTO_UDP, 5140)
	answers("a port given to another guest", steady, viaOther)
	guests.Store(&[]Guest{{Port: "vt-a", Forwards: []Forward{fwdWeb}}})
	eventually("a port taken away", question{l.other, "", "udp", "192.0.2.1:8443", viaHost})
	for range 3 {
		if got := steady(); got != viaOther {
			t.Errorf("a port taken away: a sender from before is answered %q, want %q", got, viaOther)
		}
	}
	held("before its port was published and taken away")
	moved := fwdWeb
	moved.HostPort = 9443
	guests.Store(&[]Guest{{Port: "vt-a", Forwards: []Forward{moved}}})
	eventually("a changed port", question{l.other, "", "tcp", "192.0.2.1:9443", viaGuest})
	l.check("a changed port", question{l.other, "outside, the old one", "tcp", "192.0.2.1:8443", viaHost})
	waitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if missing, err := AwaitForwards(waitCtx, fwdBridge, []Forward{moved}); err != nil || len(missing) != 0 {
		t.Errorf("missing %v, %v", missing, err)
	}
	must(t, removeFirewall(fwdBridge))
	eventually("rules that were removed", question{l.other, "", "tcp", "192.0.2.1:9443", viaGuest})
	// One not on the network's subnet is not published.
	stray := fwdWeb
	stray.Guest = netip.MustParseAddr("192.0.2.9")
	guests.Store(&[]Guest{{Port: "vt-a", Forwards: []Forward{stray}}})
	eventually("a guest that has gone", question{l.other, "", "tcp", "192.0.2.1:9443", ""})
	if ok, err := firewallIntact(fwdNAT(false)); err != nil || !ok {
		t.Errorf("rules are left: intact %v, %v", ok, err)
	}
	cancel()
	must(t, <-done)
}

// atLimits installs a firewall with as many rules as a spec can ask for, and
// has the checks of it say so. Once it is with the buffers the daemon has, and
// once with those of a root without CAP_NET_ADMIN on the host, as this test's
// is, where net.core.rmem_max and wmem_max are the kernel's old default. The
// answers do not all fit those, and the rules are to stay for all that.
func atLimits(t *testing.T, fw firewall) {
	t.Helper()
	defer func(size int) { netlinkBuffer = size }(netlinkBuffer)
	for _, size := range []int{netlinkBuffer, 212992} {
		netlinkBuffer = size
		must(t, removeFirewall(fw.bridge))
		got, refused, err := installFirewall(fw)
		if err != nil || refused != nil || len(got.forwards) != len(fw.forwards) {
			t.Fatalf("buffers of %d: %d of %d ports, refused %v, %v", size, len(got.forwards), len(fw.forwards), refused, err)
		}
		if ok, err := firewallIntact(fw); err != nil || !ok {
			t.Errorf("buffers of %d: intact %v, %v", size, ok, err)
		}
		if missing, err := missingForwards(fw.bridge, fw.forwards); err != nil || len(missing) != 0 {
			t.Errorf("buffers of %d: missing %v, %v", size, missing, err)
		}
	}
}

// mostPorts are as many as a network's guests may have.
func mostPorts() (out []Forward) {
	for i := range config.MaxPorts {
		f := fwdDNS
		f.HostPort = uint16(10000 + i) //nolint:gosec // it fits
		out = append(out, f)
	}
	return out
}

func TestMostForwards(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	fw := fwdNAT(true, mostPorts()...)
	fw.bridge = "sp-as-long-as-is"[:15]
	atLimits(t, fw)
}

// Each guest has rules that hold it to its address, and a network may have
// many guests.
func TestGuardOfManyGuests(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	defer func(size int) { netlinkBuffer = size }(netlinkBuffer)
	for _, size := range []int{netlinkBuffer, 212992} {
		netlinkBuffer = size
		var rules []guardRule
		for i := range byte(40) {
			rules = append(rules, guardRule{port: fmt.Sprintf("vt-%d", i), mac: net.HardwareAddr{0x52, 0x54, 0, 0, 0, i}, ips: []netip.Addr{netip.AddrFrom4([4]byte{10, 77, 0, 2 + i})}})
		}
		must(t, removeGuard(fwdBridge))
		must(t, applyGuard(fwdBridge, rules, true))
		if !guardIntact(fwdBridge, rules, true) {
			t.Errorf("buffers of %d: the rules are not there", size)
		}
	}
}

// Ports the kernel will not take do not keep the network's other rules from
// being put back.
func TestRefusedForwardsKeepTheRest(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	l := newFwdLab(t)
	refused := fwdWeb
	refused.Guest = netip.Addr{} // a rule with no address to send to
	want := fwdNAT(false, refused)
	installed, why, err := installFirewall(want)
	if err != nil || why == nil || len(installed.forwards) != 0 {
		t.Fatalf("installed %+v, refused %v, %v", installed, why, err)
	}
	var asked atomic.Pointer[firewall]
	asked.Store(&want)
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		keepFirewall(done, installed, t.Logf, func() firewall { return *asked.Load() })
	}()
	eventually := func(what string, fw firewall) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if ok, err := firewallIntact(fw); err == nil && ok {
				return
			}
		}
		t.Fatalf("%s: the rules are not there", what)
	}
	must(t, removeFirewall(fwdBridge))
	eventually("removed", fwdNAT(false))
	l.check("ports refused", question{l.other, "outside", "tcp", "10.77.0.20:22", ""})
	good := fwdNAT(false, fwdWeb)
	asked.Store(&good)
	eventually("ports it takes", good)
	close(done)
	<-ended
}
