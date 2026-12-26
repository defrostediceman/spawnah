// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bufio"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"
	"github.com/mdlayher/packet"
	"golang.org/x/sys/unix"
)

// While the host has no resolvers to pass on, guests get noDNSLease and ask
// again after half of it. One that has had none by noDNSWait after the
// network's start may never have any, as with IPv6 ones only.
const (
	noDNSLease = 5 * time.Minute
	noDNSWait  = 15 * time.Minute
)

type dhcpServer struct {
	pool *Pool
	mask net.IPMask
	// router and the host's resolvers are advertised only on networks with a
	// way out where the guests' default route is wanted: resolvers is nil on
	// the others.
	router    bool
	resolvers func() []net.IP
	// lastDNS is the last resolvers there were, for while the host has none.
	lastDNS atomic.Pointer[[]net.IP]
	// dnsUntil is when the last lease that names each resolver has ended.
	dnsUntil map[netip.Addr]time.Time
	started  time.Time
	logf     func(format string, args ...any)
	busy     chan struct{}
	// busyLog is the last Unix second an overload was logged. A guest must
	// not be able to turn dropped requests into unbounded journal traffic.
	busyLog atomic.Int64
	// granted, when set, is called once a client has been given an address
	// and before it is told so.
	granted func()
}

func newDHCPServer(pool *Pool, out, route bool, logf func(string, ...any)) *dhcpServer {
	s := &dhcpServer{
		pool:     pool,
		dnsUntil: map[netip.Addr]time.Time{},
		mask:     net.CIDRMask(pool.subnet.Bits(), 32),
		router:   out && route,
		started:  pool.now(),
		logf:     logf,
		busy:     make(chan struct{}, 8),
	}
	// The host's resolvers are off-link: only a card with the default route
	// can reach them.
	if out && route {
		s.resolvers = hostResolvers
	}
	return s
}

// dhcpConn uses a packet socket, which sees frames before the host firewall:
// one that drops DHCP cannot starve the guests.
type dhcpConn struct {
	net.PacketConn // reads
	out            net.PacketConn
	// held keeps UDP port 67 bound on the gateway so the kernel does not
	// answer a unicast renewal with "port unreachable". It is bound to the
	// bridge too: other DHCP servers of the host's have the port elsewhere.
	held *net.UDPConn
}

func (c *dhcpConn) WriteTo(b []byte, addr net.Addr) (int, error) { return c.out.WriteTo(b, addr) }

func (c *dhcpConn) Close() error {
	if c.held != nil {
		_ = c.held.Close()
	}
	return c.PacketConn.Close()
}

func newDHCPConn(bridge string, gateway net.IP, logf func(string, ...any)) (*dhcpConn, error) {
	ifc, err := net.InterfaceByName(bridge)
	if err != nil {
		return nil, err
	}
	raw, err := packet.Listen(ifc, packet.Datagram, unix.ETH_P_IP, nil)
	if err != nil {
		return nil, err
	}
	// Best effort: without it renewals still work, the client just also gets
	// an ICMP error it ignores.
	held, err := server4.NewIPv4UDPConn(bridge, &net.UDPAddr{IP: gateway, Port: dhcpv4.ServerPort})
	if err != nil {
		logf("dhcp: port %d is not held on %s: %v", dhcpv4.ServerPort, bridge, err)
	}
	return &dhcpConn{
		PacketConn: nclient4.NewBroadcastUDPConn(raw, &net.UDPAddr{Port: dhcpv4.ServerPort}),
		out:        nclient4.NewBroadcastUDPConn(raw, &net.UDPAddr{IP: gateway, Port: dhcpv4.ServerPort}),
		held:       held,
	}, nil
}

func (s *dhcpServer) serve(bridge string) (srv *server4.Server, stopped <-chan error, err error) {
	conn, err := newDHCPConn(bridge, net.IP(s.pool.Gateway().AsSlice()), s.logf)
	if err != nil {
		return nil, nil, err
	}
	srv, err = server4.NewServer(bridge, nil, s.handle, server4.WithConn(conn))
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	return srv, done, nil
}

func (s *dhcpServer) handle(conn net.PacketConn, _ net.Addr, req *dhcpv4.DHCPv4) {
	select {
	case s.busy <- struct{}{}:
		defer func() { <-s.busy }()
	default:
		now, last := time.Now().Unix(), s.busyLog.Load()
		if now-last >= int64(time.Minute/time.Second) && s.busyLog.CompareAndSwap(last, now) {
			s.logf("dhcp: dropped a request from %s: %d already in progress", req.ClientHWAddr, cap(s.busy))
		}
		return
	}
	resp := s.reply(req)
	if resp == nil {
		return
	}
	// Replies go out as broadcast frames: a client that has no address yet
	// cannot be reached any other way, and one that has still hears them.
	dst := &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
	if _, err := conn.WriteTo(resp.ToBytes(), dst); err != nil {
		s.logf("dhcp: reply to %s: %v", req.ClientHWAddr, err)
	}
}

func (s *dhcpServer) reply(req *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
	if req.OpCode != dhcpv4.OpcodeBootRequest || len(req.ClientHWAddr) == 0 {
		return nil
	}
	gateway := net.IP(s.pool.Gateway().AsSlice())
	if id := req.ServerIdentifier(); id != nil && !id.Equal(gateway) {
		return nil
	}
	mac := req.ClientHWAddr.String()
	hostname := cleanHostname(req.HostName())

	switch req.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		ip, ok := s.pool.Offer(mac)
		if !ok {
			s.logf("dhcp: no free address for %s", mac)
			return nil
		}
		return s.build(req, dhcpv4.MessageTypeOffer, ip)

	case dhcpv4.MessageTypeRequest:
		want := req.RequestedIPAddress()
		if want == nil || want.IsUnspecified() {
			want = req.ClientIPAddr // renewing
		}
		ip, ok := netip.AddrFromSlice(want.To4())
		if !ok || !s.pool.Request(mac, ip, hostname) {
			s.logf("dhcp: refused %s for %s", want, mac)
			return s.build(req, dhcpv4.MessageTypeNak, netip.Addr{})
		}
		s.logf("dhcp: leased %s to %s %s", ip, mac, hostname)
		if s.granted != nil {
			s.granted()
		}
		return s.build(req, dhcpv4.MessageTypeAck, ip)

	case dhcpv4.MessageTypeRelease:
		if ip, ok := netip.AddrFromSlice(req.ClientIPAddr.To4()); ok {
			s.pool.Release(mac, ip)
		}

	case dhcpv4.MessageTypeDecline:
		if ip, ok := netip.AddrFromSlice(req.RequestedIPAddress().To4()); ok {
			s.logf("dhcp: %s declined %s: already in use", mac, ip)
			s.pool.Decline(mac, ip)
		}
	}
	return nil
}

func (s *dhcpServer) build(req *dhcpv4.DHCPv4, kind dhcpv4.MessageType, ip netip.Addr) *dhcpv4.DHCPv4 {
	gateway := net.IP(s.pool.Gateway().AsSlice())
	mods := []dhcpv4.Modifier{
		dhcpv4.WithMessageType(kind),
		dhcpv4.WithServerIP(gateway),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(gateway)),
	}
	if kind != dhcpv4.MessageTypeNak {
		dns, lease := s.dns()
		mods = append(mods,
			dhcpv4.WithYourIP(net.IP(ip.AsSlice())),
			dhcpv4.WithNetmask(s.mask),
			dhcpv4.WithLeaseTime(uint32(lease.Seconds())),
		)
		if s.router {
			mods = append(mods, dhcpv4.WithRouter(gateway))
		}
		if len(dns) > 0 {
			mods = append(mods, dhcpv4.WithDNS(dns...))
		}
	}
	resp, err := dhcpv4.NewReplyFromRequest(req, mods...)
	if err != nil {
		s.logf("dhcp: building reply for %s: %v", req.ClientHWAddr, err)
		return nil
	}
	return resp
}

// dns is the resolvers to advertise and the lease to give with them. They are
// read for each reply: a network can start before the host knows its own, and
// they change when it moves.
func (s *dhcpServer) dns() ([]net.IP, time.Duration) {
	if s.resolvers == nil {
		return nil, LeaseTime
	}
	if ips := s.resolvers(); len(ips) > 0 {
		s.lastDNS.Store(&ips)
		return ips, LeaseTime
	}
	if last := s.lastDNS.Load(); last != nil {
		return *last, noDNSLease
	}
	if s.pool.now().Sub(s.started) < noDNSWait {
		return nil, noDNSLease
	}
	return nil, LeaseTime
}

// given is the resolvers guests may have been told of: those there are now,
// and those there were for as long as a lease that names them can last. A
// guest has the new ones when it renews. Only one goroutine calls it.
func (s *dhcpServer) given() []netip.Addr {
	now := s.pool.now()
	ips, _ := s.dns()
	for _, ip := range ips {
		if addr, ok := netip.AddrFromSlice(ip.To4()); ok {
			s.dnsUntil[addr] = now.Add(LeaseTime)
		}
	}
	maps.DeleteFunc(s.dnsUntil, func(_ netip.Addr, until time.Time) bool { return until.Before(now) })
	return slices.SortedFunc(maps.Keys(s.dnsUntil), netip.Addr.Compare)
}

// resolvConfs are where the host's resolvers are read. A test replaces them.
var resolvConfs = []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"}

// hostResolvers prefers resolved's upstream list: its stub at 127.0.0.53 is
// useless to a guest.
func hostResolvers() []net.IP {
	for _, path := range resolvConfs {
		if ips := resolversIn(path); len(ips) > 0 {
			return ips
		}
	}
	return nil
}

func resolversIn(path string) []net.IP {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var ips []net.IP
	sc := bufio.NewScanner(f)
	for sc.Scan() && len(ips) < 3 {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip := net.ParseIP(fields[1]).To4()
		if ip == nil || ip.IsLoopback() {
			continue
		}
		ips = append(ips, ip)
	}
	return ips
}
