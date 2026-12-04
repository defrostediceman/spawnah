// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

func testPool(t *testing.T, cidr string) (*Pool, *time.Time) {
	t.Helper()
	p, err := NewPool(netip.MustParsePrefix(cidr), filepath.Join(t.TempDir(), "nets", "lan", "leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	return p, &now
}

func TestPoolAllocation(t *testing.T) {
	p, now := testPool(t, "10.0.0.0/29") // usable: .2 to .6 (.1 gateway, .7 broadcast)

	a, ok := p.Offer("aa", "web")
	if !ok || a.String() != "10.0.0.2" {
		t.Fatalf("first offer = %s, %v", a, ok)
	}
	if again, _ := p.Offer("aa", ""); again != a {
		t.Errorf("same client got %s then %s", a, again)
	}
	for i, mac := range []string{"bb", "cc", "dd", "ee"} {
		ip, ok := p.Offer(mac, "")
		if want := netip.AddrFrom4([4]byte{10, 0, 0, byte(3 + i)}); !ok || ip != want {
			t.Fatalf("%s: got %s, %v; want %s", mac, ip, ok, want)
		}
	}
	if ip, ok := p.Offer("ff", ""); ok {
		t.Fatalf("full pool handed out %s", ip)
	}

	// An expired lease is reclaimed only once the pool has nothing free.
	*now = now.Add(LeaseTime + time.Minute)
	if _, ok := p.Offer("bb", ""); !ok { // bb renews and is fresh again
		t.Fatal("renewal failed")
	}
	ip, ok := p.Offer("ff", "")
	if !ok || ip.String() != "10.0.0.2" {
		t.Fatalf("reclaim: got %s, %v", ip, ok)
	}
	if p.Request("aa", a, "") {
		t.Error("the client whose address was reclaimed can still confirm it")
	}
}

func TestPoolRequestAndRelease(t *testing.T) {
	p, _ := testPool(t, "10.0.0.0/24")
	ip, _ := p.Offer("aa", "web")

	if !p.Request("aa", ip, "") {
		t.Error("client cannot confirm its own offer")
	}
	if p.Request("bb", ip, "") {
		t.Error("another client confirmed an address it does not hold")
	}
	if p.Request("aa", ip.Next(), "") {
		t.Error("client confirmed an address it was not offered")
	}

	// A released address stays with its client while others are free.
	p.Release("aa")
	if other, _ := p.Offer("bb", ""); other == ip {
		t.Error("released address given to another client while the pool had room")
	}
	if back, _ := p.Offer("aa", ""); back != ip {
		t.Errorf("returning client got %s, had %s", back, ip)
	}
}

func TestPoolPersists(t *testing.T) {
	p, _ := testPool(t, "10.0.0.0/24")
	ip, _ := p.Offer("aa", "web")

	q, err := NewPool(p.subnet, p.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := q.Offer("aa", ""); got != ip {
		t.Errorf("after reload: %s, want %s", got, ip)
	}
	leases, err := ReadLeases(p.path)
	if err != nil || len(leases) != 1 || leases[0].Hostname != "web" {
		t.Errorf("ReadLeases = %+v, %v", leases, err)
	}

	// Leases from before a subnet change are dropped.
	moved, err := NewPool(netip.MustParsePrefix("10.9.0.0/24"), p.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := moved.Offer("aa", ""); got.String() != "10.9.0.2" {
		t.Errorf("after subnet change: %s", got)
	}

	if err := os.WriteFile(p.path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPool(p.subnet, p.path); err == nil {
		t.Error("corrupt lease file accepted")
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
	s := newDHCPServer(p, true, t.Logf)
	s.dns = []net.IP{net.IPv4(192, 0, 2, 53)}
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

func TestDHCPIsolatedAdvertisesNoRoute(t *testing.T) {
	p, _ := testPool(t, "10.60.0.0/24")
	offer := newDHCPServer(p, false, t.Logf).reply(request(t, dhcpv4.MessageTypeDiscover, "52:54:00:00:00:01"))
	if offer == nil {
		t.Fatal("no offer")
	}
	if len(offer.Router()) != 0 || len(offer.DNS()) != 0 {
		t.Errorf("isolated network advertises router %v, dns %v", offer.Router(), offer.DNS())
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
	for _, c := range []Config{
		{Subnet: good.Subnet},
		{Bridge: "sp-x"},
		{Bridge: "sp-x", Subnet: netip.MustParsePrefix("10.0.0.5/24")},
		{Bridge: "sp-x", Subnet: netip.MustParsePrefix("fd00::/64")},
	} {
		if err := c.validate(); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}
