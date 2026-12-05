// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bufio"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"
	"github.com/mdlayher/packet"
	"golang.org/x/sys/unix"
)

// dhcpServer answers DHCP on one bridge from a Pool.
type dhcpServer struct {
	pool *Pool
	mask net.IPMask
	// router and dns are advertised only on networks with a way out.
	router bool
	dns    []net.IP
	logf   func(format string, args ...any)
	// busy bounds the requests handled at once. One that arrives when it is
	// full is dropped, and the client asks again: a guest flooding the
	// server cannot make it queue work without limit.
	busy chan struct{}
	// granted, when set, is called once a client has been given an address
	// and before it is told so.
	granted func()
}

func newDHCPServer(pool *Pool, nat bool, logf func(string, ...any)) *dhcpServer {
	s := &dhcpServer{
		pool:   pool,
		mask:   net.CIDRMask(pool.subnet.Bits(), 32),
		router: nat,
		logf:   logf,
		busy:   make(chan struct{}, 8),
	}
	if nat {
		s.dns = hostResolvers()
	}
	return s
}

// dhcpConn reads and writes DHCP as raw frames on the bridge.
//
// A packet socket sees frames before the host's packet filter does, so a host
// firewall that drops DHCP on an interface it does not know (firewalld's
// default zone does) cannot starve the guests of addresses, and spawnah needs
// no arrangement with it. Requests are read whatever address they were sent
// to; replies leave from the gateway address.
type dhcpConn struct {
	net.PacketConn // reads
	out            net.PacketConn
	// held keeps UDP port 67 bound on the gateway so the kernel does not
	// answer a unicast renewal with "port unreachable". Nothing reads it.
	held *net.UDPConn
}

func (c *dhcpConn) WriteTo(b []byte, addr net.Addr) (int, error) { return c.out.WriteTo(b, addr) }

func (c *dhcpConn) Close() error {
	if c.held != nil {
		_ = c.held.Close()
	}
	return c.PacketConn.Close()
}

func newDHCPConn(bridge string, gateway net.IP) (*dhcpConn, error) {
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
	held, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: gateway, Port: dhcpv4.ServerPort})
	return &dhcpConn{
		PacketConn: nclient4.NewBroadcastUDPConn(raw, &net.UDPAddr{Port: dhcpv4.ServerPort}),
		out:        nclient4.NewBroadcastUDPConn(raw, &net.UDPAddr{IP: gateway, Port: dhcpv4.ServerPort}),
		held:       held,
	}, nil
}

// serve answers DHCP on the bridge until the returned server is closed.
// stopped receives the reason serving ended, which it does on its own if the
// socket fails, when the bridge is taken away for instance.
func (s *dhcpServer) serve(bridge string) (srv *server4.Server, stopped <-chan error, err error) {
	conn, err := newDHCPConn(bridge, net.IP(s.pool.Gateway().AsSlice()))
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

// reply builds the answer to req, or nil when there is nothing to say.
func (s *dhcpServer) reply(req *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
	if req.OpCode != dhcpv4.OpcodeBootRequest || len(req.ClientHWAddr) == 0 {
		return nil
	}
	gateway := net.IP(s.pool.Gateway().AsSlice())
	// The client picked another server's offer.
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
		mods = append(mods,
			dhcpv4.WithYourIP(net.IP(ip.AsSlice())),
			dhcpv4.WithNetmask(s.mask),
			dhcpv4.WithLeaseTime(uint32(LeaseTime.Seconds())),
		)
		if s.router {
			mods = append(mods, dhcpv4.WithRouter(gateway))
		}
		if len(s.dns) > 0 {
			mods = append(mods, dhcpv4.WithDNS(s.dns...))
		}
	}
	resp, err := dhcpv4.NewReplyFromRequest(req, mods...)
	if err != nil {
		s.logf("dhcp: building reply for %s: %v", req.ClientHWAddr, err)
		return nil
	}
	return resp
}

// hostResolvers returns the DNS servers this host uses, for guests to use
// too. systemd-resolved's stub (127.0.0.53) is no use to a guest, so its list
// of upstream servers is read first.
func hostResolvers() []net.IP {
	for _, path := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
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
