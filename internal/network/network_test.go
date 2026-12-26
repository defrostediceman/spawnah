// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/nftables/expr"
	"github.com/insomniacslk/dhcp/dhcpv4"
)

func testPool(t *testing.T, cidr string) (*Pool, *time.Time) {
	t.Helper()
	p, err := NewPool(netip.MustParsePrefix(cidr), filepath.Join(t.TempDir(), "nets", "lan", "leases.json"), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	return p, &now
}

func lease(t *testing.T, p *Pool, mac, hostname string) netip.Addr {
	t.Helper()
	ip, ok := p.Offer(mac)
	if !ok || !p.Request(mac, ip, hostname) {
		t.Fatalf("%s: no lease (offered %s, %v)", mac, ip, ok)
	}
	return ip
}

func TestForwardingFollowsTheNetworksThatNeedIt(t *testing.T) {
	dir := t.TempDir()
	sysctl := filepath.Join(dir, "ip_forward")
	state := filepath.Join(dir, "state")
	oldPath, oldDir := ipForwardPath, forwardDir
	ipForwardPath, forwardDir = sysctl, state
	t.Cleanup(func() { ipForwardPath, forwardDir = oldPath, oldDir })

	write := func(v string) {
		t.Helper()
		if err := os.WriteFile(sysctl, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(sysctl)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	write("0\n")
	if err := enableForwarding("sp-a"); err != nil {
		t.Fatal(err)
	}
	if err := enableForwarding("sp-b"); err != nil {
		t.Fatal(err)
	}
	if read() != "1" {
		t.Fatalf("two networks: %s", read())
	}
	if err := releaseForwarding("sp-a"); err != nil {
		t.Fatal(err)
	}
	if read() != "1" {
		t.Fatalf("one network still up: %s", read())
	}
	if err := releaseForwarding("sp-b"); err != nil {
		t.Fatal(err)
	}
	if read() != "0" {
		t.Fatalf("last network gone: %s", read())
	}

	// Already on, for something else: bringing a network up and down leaves it.
	write("1\n")
	if err := enableForwarding("sp-c"); err != nil {
		t.Fatal(err)
	}
	if err := releaseForwarding("sp-c"); err != nil {
		t.Fatal(err)
	}
	if read() != "1" {
		t.Fatalf("forwarding that was already on: %s", read())
	}
}

func TestForwardingConcurrent(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldDir := ipForwardPath, forwardDir
	ipForwardPath, forwardDir = filepath.Join(dir, "ip_forward"), filepath.Join(dir, "state")
	t.Cleanup(func() { ipForwardPath, forwardDir = oldPath, oldDir })
	if err := os.WriteFile(ipForwardPath, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const networks = 20
	var wg sync.WaitGroup
	for i := range networks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := enableForwarding(fmt.Sprintf("sp-%d", i)); err != nil {
				t.Errorf("enable: %v", err)
			}
		}()
	}
	wg.Wait()
	if got, err := os.ReadFile(ipForwardPath); err != nil || string(got) != "1\n" {
		t.Fatalf("forwarding after enable = %q, %v", got, err)
	}

	for i := range networks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := releaseForwarding(fmt.Sprintf("sp-%d", i)); err != nil {
				t.Errorf("release: %v", err)
			}
		}()
	}
	wg.Wait()
	if got, err := os.ReadFile(ipForwardPath); err != nil || string(got) != "0\n" {
		t.Fatalf("forwarding after release = %q, %v", got, err)
	}
}

func TestForwardingStateFailureDoesNotEnableIt(t *testing.T) {
	dir := t.TempDir()
	oldPath, oldDir := ipForwardPath, forwardDir
	ipForwardPath, forwardDir = filepath.Join(dir, "ip_forward"), filepath.Join(dir, "state")
	t.Cleanup(func() { ipForwardPath, forwardDir = oldPath, oldDir })
	if err := os.WriteFile(ipForwardPath, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forwardDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := enableForwarding("sp-a"); err == nil {
		t.Fatal("forwarding enabled without a state directory")
	}
	if got, err := os.ReadFile(ipForwardPath); err != nil || string(got) != "0\n" {
		t.Fatalf("forwarding after failed enable = %q, %v", got, err)
	}
}

func TestPoolAllocation(t *testing.T) {
	p, now := testPool(t, "10.0.0.0/29") // usable: .2 to .6 (.1 gateway, .7 broadcast)

	a := lease(t, p, "aa", "web")
	if a.String() != "10.0.0.2" {
		t.Fatalf("first lease = %s", a)
	}
	if again, _ := p.Offer("aa"); again != a {
		t.Errorf("same client got %s then %s", a, again)
	}
	for i, mac := range []string{"bb", "cc", "dd", "ee"} {
		ip := lease(t, p, mac, "")
		if want := netip.AddrFrom4([4]byte{10, 0, 0, byte(3 + i)}); ip != want {
			t.Fatalf("%s: got %s, want %s", mac, ip, want)
		}
	}
	if ip, ok := p.Offer("ff"); ok {
		t.Fatalf("full pool handed out %s", ip)
	}

	// An expired lease is reclaimed only once the pool has nothing free.
	*now = now.Add(LeaseTime + time.Minute)
	lease(t, p, "bb", "") // bb renews and is fresh again
	ip, ok := p.Offer("ff")
	if !ok || ip.String() != "10.0.0.2" {
		t.Fatalf("reclaim: got %s, %v", ip, ok)
	}
	if p.Request("aa", a, "") {
		t.Error("the client whose address was reclaimed can still confirm it")
	}
}

func TestPoolKeepsAnExpiredLeaseWhosePortIsUp(t *testing.T) {
	p, now := testPool(t, "10.0.0.0/30") // one usable address, .2
	ip := lease(t, p, "aa", "web")
	*now = now.Add(LeaseTime + time.Minute)
	p.setLive(map[string]bool{"aa": true})
	if got, ok := p.Offer("bb"); ok {
		t.Fatalf("handed %s to someone else while aa's port is up", got)
	}
	p.setLive(nil)
	if got, ok := p.Offer("bb"); !ok || got != ip {
		t.Fatalf("once the port is gone: %s, %v", got, ok)
	}
}

func TestPoolOffersAreShortLived(t *testing.T) {
	p, now := testPool(t, "10.0.0.0/29")

	// Discovers alone fill the pool only for as long as an offer lasts.
	for _, mac := range []string{"a1", "a2", "a3", "a4", "a5"} {
		if _, ok := p.Offer(mac); !ok {
			t.Fatalf("%s: no offer", mac)
		}
	}
	if ip, ok := p.Offer("bb"); ok {
		t.Fatalf("offered %s while every address was on offer", ip)
	}
	if again, _ := p.Offer("a1"); again.String() != "10.0.0.2" {
		t.Errorf("a repeated discover moved the offer to %s", again)
	}
	if leases, _ := ReadLeases(p.path); len(leases) != 0 {
		t.Errorf("offers were stored as leases: %+v", leases)
	}

	*now = now.Add(offerTime + time.Second)
	ip, ok := p.Offer("bb")
	if !ok || ip.String() != "10.0.0.2" {
		t.Fatalf("after the offers lapsed: %s, %v", ip, ok)
	}
	if p.Request("a1", ip, "") {
		t.Error("a lapsed offer was confirmed")
	}
}

func TestPoolRequestAndRelease(t *testing.T) {
	p, _ := testPool(t, "10.0.0.0/24")
	ip, _ := p.Offer("aa")

	if p.Request("bb", ip, "") {
		t.Error("another client confirmed an address it was not offered")
	}
	if p.Request("aa", ip.Next(), "") {
		t.Error("client confirmed an address it was not offered")
	}
	if !p.Request("aa", ip, "web") {
		t.Error("client cannot confirm its own offer")
	}

	// Only the holder, naming the address it holds, can release it.
	p.Release("bb", ip)
	p.Release("aa", ip.Next())
	if !p.Request("aa", ip, "") {
		t.Error("a release that did not match the lease ended it")
	}

	// A released address stays with its client while others are free.
	p.Release("aa", ip)
	if other := lease(t, p, "bb", ""); other == ip {
		t.Error("released address given to another client while the pool had room")
	}
	if back, _ := p.Offer("aa"); back != ip {
		t.Errorf("returning client got %s, had %s", back, ip)
	}
}

func TestPoolDecline(t *testing.T) {
	p, _ := testPool(t, "10.0.0.0/24")
	ip := lease(t, p, "aa", "")

	// The address is in use by something else: the client must get another.
	p.Decline("aa", ip)
	if next := lease(t, p, "aa", ""); next == ip {
		t.Errorf("declined address %s handed straight back", ip)
	}
	if other := lease(t, p, "bb", ""); other == ip {
		t.Errorf("declined address %s handed to another client", ip)
	}
}

func TestPoolReservations(t *testing.T) {
	p, now := testPool(t, "10.0.0.0/29") // usable: .2 to .6
	fixed := map[string]netip.Addr{"ff": netip.MustParseAddr("10.0.0.2")}
	var readErr error
	p.reserved = func() (map[string]netip.Addr, error) { return fixed, readErr }

	// A reserved address is never handed to anyone else, even first in line.
	if got := lease(t, p, "aa", ""); got.String() != "10.0.0.3" {
		t.Errorf("dynamic client got %s", got)
	}
	if got := lease(t, p, "ff", ""); got.String() != "10.0.0.2" {
		t.Errorf("reserved client got %s", got)
	}
	if p.Request("ff", netip.MustParseAddr("10.0.0.4"), "") {
		t.Error("reserved client was allowed a different address")
	}
	if p.Request("bb", netip.MustParseAddr("10.0.0.2"), "") {
		t.Error("another client took a reserved address")
	}
	for _, mac := range []string{"bb", "cc", "dd"} {
		lease(t, p, mac, "")
	}
	if ip, ok := p.Offer("ee"); ok {
		t.Errorf("full pool gave out %s", ip)
	}

	// An address reserved after someone leased it moves to its new owner,
	// once the list is read again.
	fixed["gg"] = netip.MustParseAddr("10.0.0.3")
	*now = now.Add(reservedFor + time.Second)
	if p.Request("aa", netip.MustParseAddr("10.0.0.3"), "") {
		t.Error("the old holder renewed an address now reserved for another")
	}
	if got := lease(t, p, "gg", ""); got.String() != "10.0.0.3" {
		t.Errorf("newly reserved client got %s", got)
	}

	stored, _ := ReadLeases(p.path)
	for _, l := range stored {
		if l.MAC == "aa" {
			t.Errorf("the evicted lease is still stored: %+v", l)
		}
	}

	// While the list cannot be read, the last one stays in force.
	readErr = errors.New("unit directory unreadable")
	*now = now.Add(reservedFor + time.Second)
	if p.Request("bb", netip.MustParseAddr("10.0.0.2"), "") {
		t.Error("a reserved address was given away while the list could not be read")
	}
	readErr = nil

	// A reserved address found in use by something else is not handed out
	// again and again.
	p.Decline("gg", netip.MustParseAddr("10.0.0.3"))
	if ip, ok := p.Offer("gg"); ok {
		t.Errorf("declined reserved address %s offered again", ip)
	}
	*now = now.Add(LeaseTime + time.Second)
	if got := lease(t, p, "gg", ""); got.String() != "10.0.0.3" {
		t.Errorf("after the decline lapsed: %s", got)
	}

	// A reservation outside the subnet is ignored, not served.
	fixed["hh"] = netip.MustParseAddr("192.0.2.9")
	*now = now.Add(reservedFor + time.Second)
	if ip, ok := p.Offer("hh"); ok && ip.String() == "192.0.2.9" {
		t.Errorf("offered %s from outside the subnet", ip)
	}
}

func TestPoolPersists(t *testing.T) {
	p, _ := testPool(t, "10.0.0.0/24")
	ip := lease(t, p, "aa", "web")

	q, err := NewPool(p.subnet, p.path, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := q.Offer("aa"); got != ip {
		t.Errorf("after reload: %s, want %s", got, ip)
	}
	leases, err := ReadLeases(p.path)
	if err != nil || len(leases) != 1 || leases[0].Hostname != "web" {
		t.Errorf("ReadLeases = %+v, %v", leases, err)
	}

	// Leases from before a subnet change are dropped.
	moved, err := NewPool(netip.MustParsePrefix("10.9.0.0/24"), p.path, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := moved.Offer("aa"); got.String() != "10.9.0.2" {
		t.Errorf("after subnet change: %s", got)
	}

	// A damaged lease file must not keep the network down.
	for _, content := range []string{"not json", "", `[{"mac":`} {
		if err := os.WriteFile(p.path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		fresh, err := NewPool(p.subnet, p.path, t.Logf)
		if err != nil {
			t.Fatalf("lease file %q: %v", content, err)
		}
		if got := lease(t, fresh, "cc", ""); got.String() != "10.0.0.2" {
			t.Errorf("lease file %q: first lease %s", content, got)
		}
	}
}

func TestCleanHostname(t *testing.T) {
	for in, want := range map[string]string{
		"web": "web", "Web-1": "Web-1", "": "", "a\nb": "", "-x": "", "a b": "",
		"x\x1b[2J": "", strings.Repeat("a", 64): "",
	} {
		if got := cleanHostname(in); got != want {
			t.Errorf("cleanHostname(%q) = %q, want %q", in, got, want)
		}
	}
}

func request(t *testing.T, kind dhcpv4.MessageType, mac string, mods ...dhcpv4.Modifier) *dhcpv4.DHCPv4 {
	t.Helper()
	hw, err := net.ParseMAC(mac)
	if err != nil {
		t.Fatal(err)
	}
	req, err := dhcpv4.New(append([]dhcpv4.Modifier{dhcpv4.WithHwAddr(hw), dhcpv4.WithMessageType(kind)}, mods...)...)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestDHCPExchange(t *testing.T) {
	p, _ := testPool(t, "10.50.0.0/24")
	s := newDHCPServer(p, true, true, t.Logf)
	s.resolvers = func() []net.IP { return []net.IP{net.IPv4(192, 0, 2, 53)} }
	const mac = "52:54:00:00:00:01"

	offer := s.reply(request(t, dhcpv4.MessageTypeDiscover, mac))
	if offer == nil || offer.MessageType() != dhcpv4.MessageTypeOffer || offer.YourIPAddr.String() != "10.50.0.2" {
		t.Fatalf("offer = %v", offer)
	}
	if r := offer.Router(); len(r) != 1 || r[0].String() != "10.50.0.1" {
		t.Errorf("router = %v", r)
	}
	if d := offer.DNS(); len(d) != 1 || d[0].String() != "192.0.2.53" {
		t.Errorf("dns = %v", d)
	}
	if ones, _ := offer.SubnetMask().Size(); ones != 24 {
		t.Errorf("mask = %v", offer.SubnetMask())
	}
	if offer.ServerIdentifier().String() != "10.50.0.1" {
		t.Errorf("server id = %v", offer.ServerIdentifier())
	}

	ack := s.reply(request(t, dhcpv4.MessageTypeRequest, mac,
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(offer.YourIPAddr)),
		dhcpv4.WithOption(dhcpv4.OptHostName("web"))))
	if ack == nil || ack.MessageType() != dhcpv4.MessageTypeAck {
		t.Fatalf("ack = %v", ack)
	}
	if leases, _ := ReadLeases(p.path); len(leases) != 1 || leases[0].Hostname != "web" || leases[0].MAC != mac {
		t.Errorf("leases = %+v", leases)
	}

	// Renewal names the address in ciaddr rather than an option.
	renew := request(t, dhcpv4.MessageTypeRequest, mac)
	renew.ClientIPAddr = offer.YourIPAddr
	if r := s.reply(renew); r == nil || r.MessageType() != dhcpv4.MessageTypeAck {
		t.Errorf("renewal = %v", r)
	}

	nak := s.reply(request(t, dhcpv4.MessageTypeRequest, "52:54:00:00:00:02",
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(offer.YourIPAddr))))
	if nak == nil || nak.MessageType() != dhcpv4.MessageTypeNak {
		t.Errorf("request for another client's address = %v", nak)
	}

	// A request addressed to a different server is not ours to answer.
	other := request(t, dhcpv4.MessageTypeRequest, mac,
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.IPv4(10, 50, 0, 99))))
	if r := s.reply(other); r != nil {
		t.Errorf("answered a request for another server: %v", r)
	}
}

func TestDHCPDropsARequestWhenBusy(t *testing.T) {
	p, _ := testPool(t, "10.50.0.0/24")
	var lines []string
	s := newDHCPServer(p, true, true, func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	for range cap(s.busy) {
		s.busy <- struct{}{}
	}
	s.handle(nil, nil, request(t, dhcpv4.MessageTypeDiscover, "52:54:00:00:00:01"))
	s.handle(nil, nil, request(t, dhcpv4.MessageTypeDiscover, "52:54:00:00:00:02"))
	if len(lines) != 1 || !strings.Contains(lines[0], "dropped a request") || !strings.Contains(lines[0], "52:54:00:00:00:01") {
		t.Fatalf("log = %q", lines)
	}
}

func TestDHCPIsolatedAdvertisesNoRoute(t *testing.T) {
	p, _ := testPool(t, "10.60.0.0/24")
	offer := newDHCPServer(p, false, true, t.Logf).reply(request(t, dhcpv4.MessageTypeDiscover, "52:54:00:00:00:01"))
	if offer == nil {
		t.Fatal("no offer")
	}
	if len(offer.Router()) != 0 || len(offer.DNS()) != 0 {
		t.Errorf("isolated network advertises router %v, dns %v", offer.Router(), offer.DNS())
	}
}

// default_route = false: an address, but no router and no resolvers, which
// the guest could not reach without one.
func TestDHCPNoDefaultRoute(t *testing.T) {
	p, _ := testPool(t, "10.61.0.0/24")
	s := newDHCPServer(p, true, false, t.Logf)
	offer := s.reply(request(t, dhcpv4.MessageTypeDiscover, "52:54:00:00:00:01"))
	if offer == nil {
		t.Fatal("no offer")
	}
	if s.resolvers != nil || len(offer.Router()) != 0 || len(offer.DNS()) != 0 || offer.YourIPAddr.IsUnspecified() {
		t.Errorf("router %v, dns %v, address %v", offer.Router(), offer.DNS(), offer.YourIPAddr)
	}
	if got := offer.IPAddressLeaseTime(0); got != LeaseTime {
		t.Errorf("lease = %v", got)
	}
}

// A network can start before the host knows its resolvers: a guest that got
// none asks again soon, and has them, and later changes, when it renews.
func TestDHCPReadsResolversPerReply(t *testing.T) {
	p, now := testPool(t, "10.62.0.0/24")
	s := newDHCPServer(p, true, true, t.Logf)
	var host []net.IP
	one, two := []net.IP{net.IPv4(192, 0, 2, 1)}, []net.IP{net.IPv4(192, 0, 2, 2)}
	s.resolvers = func() []net.IP { return host }
	const mac = "52:54:00:00:00:01"

	offer := s.reply(request(t, dhcpv4.MessageTypeDiscover, mac))
	if offer == nil {
		t.Fatal("no offer")
	}
	renew := request(t, dhcpv4.MessageTypeRequest, mac)
	renew.ClientIPAddr = offer.YourIPAddr
	for _, step := range []struct {
		name  string
		after time.Duration
		host  []net.IP
		want  string
		lease time.Duration
	}{
		{"the host is still booting", 0, nil, "[]", noDNSLease},
		{"still", noDNSWait - time.Second, nil, "[]", noDNSLease},
		{"it may never have any", time.Second, nil, "[]", LeaseTime},
		{"it has one after all", 30 * time.Minute, one, "[192.0.2.1]", LeaseTime},
		{"another", 30 * time.Minute, two, "[192.0.2.2]", LeaseTime},
		{"none for a moment", 30 * time.Minute, nil, "[192.0.2.2]", noDNSLease},
		{"none for long", 2 * noDNSWait, nil, "[192.0.2.2]", noDNSLease},
		{"one again", time.Minute, one, "[192.0.2.1]", LeaseTime},
	} {
		host, *now = step.host, now.Add(step.after)
		ack := s.reply(renew)
		if ack == nil || ack.MessageType() != dhcpv4.MessageTypeAck {
			t.Fatalf("%s: %v", step.name, ack)
		}
		if got := fmt.Sprint(ack.DNS()); got != step.want {
			t.Errorf("%s: dns = %s, want %s", step.name, got, step.want)
		}
		if got := ack.IPAddressLeaseTime(0); got != step.lease {
			t.Errorf("%s: lease = %v, want %v", step.name, got, step.lease)
		}
	}
}

func TestResolversIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	conf := "# comment\nnameserver 127.0.0.53\nnameserver 192.0.2.1\nnameserver fd00::1\nsearch lan\nnameserver 192.0.2.2\n"
	if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	got := resolversIn(path)
	if len(got) != 2 || got[0].String() != "192.0.2.1" || got[1].String() != "192.0.2.2" {
		t.Errorf("resolvers = %v", got)
	}
}

func TestNames(t *testing.T) {
	if got := tableName("sp-0123abcdef"); got != "spawnah_sp_0123abcdef" {
		t.Errorf("tableName = %s", got)
	}
	mac := bridgeMAC("sp-0123abcdef")
	if mac[0]&0x01 != 0 || mac[0]&0x02 == 0 {
		t.Errorf("bridge MAC %s is not a locally administered unicast address", mac)
	}
	if mac.String() != bridgeMAC("sp-0123abcdef").String() {
		t.Error("bridge MAC is not stable")
	}
}

func TestConfigValidate(t *testing.T) {
	good := Config{Bridge: "sp-x", Subnet: netip.MustParsePrefix("10.0.0.0/24")}
	if err := good.validate(); err != nil {
		t.Error(err)
	}
	if err := (Config{Bridge: "sp-x", Mode: Switch}).validate(); err != nil {
		t.Errorf("a switch: %v", err)
	}
	for _, c := range []Config{
		{Subnet: good.Subnet},
		{Bridge: "sp-x"},
		{Bridge: "sp-x", Subnet: netip.MustParsePrefix("10.0.0.5/24")},
		{Bridge: "sp-x", Subnet: netip.MustParsePrefix("fd00::/64")},
		{Bridge: "sp-x", Mode: Switch, Subnet: good.Subnet},
		{Bridge: "sp-x", Mode: Switch, IsolateGuests: true},
		{Bridge: "sp-x", Mode: Switch, Block: Block{Host: true}},
		{Bridge: "sp-x", Mode: Isolated, Subnet: good.Subnet, Block: Block{Nets: []netip.Prefix{good.Subnet}}},
	} {
		if err := c.validate(); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

// A guest may send from the address the pool has down for it and the one
// reserved for it, and a guest with neither from none.
func TestGuardRules(t *testing.T) {
	pool, err := NewPool(netip.MustParsePrefix("10.9.0.0/24"), filepath.Join(t.TempDir(), "leases.json"), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	const leased, fixed, both, fresh = "02:00:00:00:00:01", "02:00:00:00:00:02", "02:00:00:00:00:03", "02:00:00:00:00:04"
	pool.reserved = func() (map[string]netip.Addr, error) {
		return map[string]netip.Addr{fixed: netip.MustParseAddr("10.9.0.20"), both: netip.MustParseAddr("10.9.0.30")}, nil
	}
	g := &guard{bridge: "sp-test", pool: pool, logf: t.Logf, guests: func() ([]Guest, error) {
		return []Guest{
			{Port: "vt-d", MAC: fresh}, {Port: "vt-a", MAC: leased}, {Port: "vt-b", MAC: fixed}, {Port: "vt-c", MAC: both},
			{Port: "vt-x", MAC: "not a mac"}, {Port: "", MAC: leased},
		}, nil
	}}
	g.refresh()
	// A reservation counts before any client has asked for an address.
	want := "vt-a " + leased + " []\nvt-b " + fixed + " [10.9.0.20]\nvt-c " + both + " [10.9.0.30]\nvt-d " + fresh + " []\n"
	if got := describeGuard(g.rules()); got != want {
		t.Errorf("before any lease:\n%s\nwant:\n%s", got, want)
	}

	ip, ok := pool.Offer(leased)
	if !ok || !pool.Request(leased, ip, "") {
		t.Fatal("no lease")
	}
	want = strings.Replace(want, "vt-a "+leased+" []", "vt-a "+leased+" [10.9.0.2]", 1)
	if got := describeGuard(g.rules()); got != want {
		t.Errorf("after a lease:\n%s\nwant:\n%s", got, want)
	}

	// A lapsed or released lease still counts until the address goes to
	// another.
	pool.Release(leased, ip)
	if got := describeGuard(g.rules()); got != want {
		t.Errorf("after a release:\n%s\nwant:\n%s", got, want)
	}

	// A list that cannot be read leaves the last one in force.
	g.guests = func() ([]Guest, error) { return nil, errors.New("units unreadable") }
	g.refresh()
	if describeGuard(g.rules()) != want {
		t.Error("an unreadable list dropped the guests")
	}
}

// What firewallIntact expects follows what applyFirewall makes, with and
// without the guests kept apart.
func TestExprTextSeesAChangedVerdict(t *testing.T) {
	plan := planFirewall(firewall{bridge: "sp-x", subnet: netip.MustParsePrefix("10.9.0.0/24"), mode: Isolated})
	text := exprText(plan[0].rules[0])
	changed := append([]expr.Any{}, plan[0].rules[0]...)
	changed[len(changed)-1] = &expr.Verdict{Kind: expr.VerdictAccept}
	if exprText(changed) == text {
		t.Fatal("an accept looks like the rule it replaced")
	}
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	if n := len(guestRules(guardRule{port: "vt-a", mac: mac})); n != rulesPerGuest {
		t.Fatalf("%d rules for a guest, want %d", n, rulesPerGuest)
	}
}

func TestWantChainsCountsTheApartRule(t *testing.T) {
	for _, mode := range []Mode{NAT, Routed, Isolated} {
		plain, apart := wantChains(mode, false), wantChains(mode, true)
		if apart["forward"].rules != plain["forward"].rules+1 {
			t.Errorf("%v: forward has %d rules apart, %d not", mode, apart["forward"].rules, plain["forward"].rules)
		}
	}
}

// Nothing from a switch reaches the host or leaves the bridge, and nothing
// reaches it from elsewhere.
func TestSwitchFirewall(t *testing.T) {
	chains := planFirewall(firewall{bridge: "sp-x", mode: Switch})
	want := wantChains(Switch, false)
	if len(chains) != len(want) {
		t.Fatalf("%d chains, want %d", len(chains), len(want))
	}
	for _, ch := range chains {
		if w, ok := want[ch.name]; !ok || len(ch.rules) != w.rules {
			t.Errorf("chain %s: %d rules, want %+v", ch.name, len(ch.rules), w)
		}
		for _, r := range ch.rules {
			if v, ok := r[len(r)-1].(*expr.Verdict); !ok || v.Kind != expr.VerdictDrop {
				t.Errorf("chain %s: a rule that is not a drop: %s", ch.name, exprText(r))
			}
		}
	}
}
