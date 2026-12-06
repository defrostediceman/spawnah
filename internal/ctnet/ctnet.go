// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package ctnet makes the network namespace a container runs in when it has
// interfaces of its own: one veth per network, the host's end a port of the
// network's bridge and the container's end configured from the network's
// DHCP server. A container runs one program and nothing in it asks for an
// address, so it is asked for here, before the program starts.
package ctnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// Dir is where named network namespaces are kept, as `ip netns` keeps them.
const Dir = "/run/netns"

// Path is the file a namespace of that name is held open by.
func Path(name string) string { return filepath.Join(Dir, name) }

// Link is one of the container's interfaces.
type Link struct {
	// Tap is the host's end, made a port of Bridge.
	Tap    string
	Bridge string
	// MAC is the container's end's address.
	MAC string
	// IP, if valid, is the address reserved for it, which is waited for.
	IP netip.Addr
}

// ParseLink reads a link given as TAP,MAC,BRIDGE or TAP,MAC,BRIDGE,IP.
func ParseLink(s string) (Link, error) {
	parts := strings.Split(s, ",")
	if len(parts) < 3 || len(parts) > 4 || parts[0] == "" || parts[2] == "" {
		return Link{}, fmt.Errorf("link %q: want TAP,MAC,BRIDGE or TAP,MAC,BRIDGE,IP", s)
	}
	if _, err := net.ParseMAC(parts[1]); err != nil {
		return Link{}, fmt.Errorf("link %q: %w", s, err)
	}
	l := Link{Tap: parts[0], MAC: parts[1], Bridge: parts[2]}
	if len(parts) == 4 {
		ip, err := netip.ParseAddr(parts[3])
		if err != nil {
			return Link{}, fmt.Errorf("link %q: %w", s, err)
		}
		l.IP = ip
	}
	return l, nil
}

// String is the form ParseLink reads.
func (l Link) String() string {
	s := l.Tap + "," + l.MAC + "," + l.Bridge
	if l.IP.IsValid() {
		s += "," + l.IP.String()
	}
	return s
}

// Name is the container's end of the i'th link, as the program sees it.
func Name(i int) string { return fmt.Sprintf("eth%d", i) }

// Up makes the namespace name with the links, first taking away whatever is
// left of an earlier one, and waits up to the context's end for each link's
// address. A link on a network with a way out gets a default route; the
// first such link's is preferred.
func Up(ctx context.Context, name string, links []Link, logf func(string, ...any)) (err error) {
	if err := Down(name, links); err != nil {
		return err
	}
	ns, err := newNamed(name)
	if err != nil {
		return fmt.Errorf("making network namespace %s: %w", name, err)
	}
	defer ns.Close()
	defer func() {
		if err != nil {
			_ = Down(name, links)
		}
	}()
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		return err
	}
	defer h.Close()
	lo, err := h.LinkByName("lo")
	if err == nil {
		err = h.LinkSetUp(lo)
	}
	if err != nil {
		return fmt.Errorf("loopback: %w", err)
	}
	for i, l := range links {
		if err := addLink(ctx, h, ns, i, l); err != nil {
			return err
		}
	}
	for i, l := range links {
		if err := configure(ctx, h, ns, i, l, logf); err != nil {
			return err
		}
	}
	return nil
}

// newNamed makes a network namespace and keeps it under Dir, leaving the
// calling thread in the one it was in.
func newNamed(name string) (netns.NsHandle, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		return 0, err
	}
	defer orig.Close()
	ns, err := netns.NewNamed(name)
	if err == nil {
		err = openUp()
	}
	if serr := netns.Set(orig); serr != nil {
		// The thread is in the wrong namespace; it must not be used again.
		// Not unlocking it makes the runtime end it.
		runtime.LockOSThread()
		return 0, serr
	}
	return ns, err
}

// openUp sets, in the namespace the calling thread is in, what an
// unprivileged program may do there. The namespace is the host's root's, and
// the container's root is an unprivileged user on the host: without this it
// could not take a port below 1024, which is what a web server listens on, or
// ping. Both are the namespace's own settings and reach nothing beyond it.
func openUp() error {
	for file, value := range map[string]string{
		"/proc/sys/net/ipv4/ip_unprivileged_port_start": "0",
		"/proc/sys/net/ipv4/ping_group_range":           "0 2147483647",
	} {
		if err := os.WriteFile(file, []byte(value), 0o644); err != nil { //nolint:gosec // a sysctl
			return err
		}
	}
	return nil
}

func addLink(ctx context.Context, h *netlink.Handle, ns netns.NsHandle, i int, l Link) error {
	mac, err := net.ParseMAC(l.MAC)
	if err != nil {
		return err
	}
	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: l.Tap},
		PeerName:  Name(i), PeerHardwareAddr: mac, PeerNamespace: netlink.NsFd(int(ns)),
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("making %s: %w", l.Tap, err)
	}
	if err := waitBridge(ctx, l.Bridge); err != nil {
		return err
	}
	br, err := netlink.LinkByName(l.Bridge)
	if err != nil {
		return err
	}
	host, err := netlink.LinkByName(l.Tap)
	if err != nil {
		return err
	}
	if err := netlink.LinkSetMaster(host, br); err != nil {
		return fmt.Errorf("attaching %s to %s: %w", l.Tap, l.Bridge, err)
	}
	if err := netlink.LinkSetUp(host); err != nil {
		return err
	}
	inner, err := h.LinkByName(Name(i))
	if err != nil {
		return err
	}
	return h.LinkSetUp(inner)
}

// waitBridge waits for the network's bridge, which its daemon makes as it
// starts.
func waitBridge(ctx context.Context, bridge string) error {
	for {
		link, err := netlink.LinkByName(bridge)
		if err == nil {
			if link.Type() != "bridge" {
				return fmt.Errorf("%s is a %s, not a bridge", bridge, link.Type())
			}
			return nil
		}
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("bridge %s did not appear: %w", bridge, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// configure asks the network for the link's address and sets it.
func configure(ctx context.Context, h *netlink.Handle, ns netns.NsHandle, i int, l Link, logf func(string, ...any)) error {
	var ack *dhcpv4.DHCPv4
	var ip netip.Addr
	for {
		lease, err := request(ctx, ns, Name(i))
		if err != nil {
			return fmt.Errorf("asking network bridge %s for an address: %w", l.Bridge, err)
		}
		ack = lease.ACK
		var ok bool
		if ip, ok = netip.AddrFromSlice(ack.YourIPAddr.To4()); !ok {
			return fmt.Errorf("bridge %s: the answer has no address", l.Bridge)
		}
		// The network reads its reservations from the units every few
		// seconds, and a container asks the moment it is made: one whose
		// unit is new can be answered before its reservation is known.
		if !l.IP.IsValid() || ip == l.IP {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("bridge %s: given %s, not the reserved %s", l.Bridge, ip, l.IP)
		case <-time.After(time.Second):
		}
	}
	mask := ack.SubnetMask()
	if mask == nil {
		return fmt.Errorf("bridge %s: the answer has no subnet mask", l.Bridge)
	}
	bits, _ := mask.Size()
	link, err := h.LinkByName(Name(i))
	if err != nil {
		return err
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: ip.AsSlice(), Mask: mask}}
	if err := h.AddrAdd(link, addr); err != nil {
		return fmt.Errorf("%s: setting %s/%d: %w", Name(i), ip, bits, err)
	}
	logf("%s: %s/%d on bridge %s", Name(i), ip, bits, l.Bridge)
	if routers := ack.Router(); len(routers) > 0 {
		route := &netlink.Route{LinkIndex: link.Attrs().Index, Gw: routers[0], Priority: 100 + i}
		if err := h.RouteAdd(route); err != nil {
			return fmt.Errorf("%s: default route through %s: %w", Name(i), routers[0], err)
		}
	}
	return nil
}

// request runs one DHCP exchange on the link. The client's socket is opened
// inside the namespace and stays in it, so the exchange itself can run on any
// thread.
func request(ctx context.Context, ns netns.NsHandle, link string) (*nclient4.Lease, error) {
	c, err := clientIn(ns, link)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	for {
		lease, err := c.Request(ctx, dhcpv4.WithOption(dhcpv4.OptParameterRequestList(dhcpv4.OptionSubnetMask, dhcpv4.OptionRouter)))
		if err == nil {
			return lease, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Second):
		}
	}
}

func clientIn(ns netns.NsHandle, link string) (*nclient4.Client, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		return nil, err
	}
	defer orig.Close()
	if err := netns.Set(ns); err != nil {
		return nil, err
	}
	c, err := nclient4.New(link, nclient4.WithTimeout(2*time.Second), nclient4.WithRetry(2))
	if serr := netns.Set(orig); serr != nil {
		runtime.LockOSThread()
		if c != nil {
			_ = c.Close()
		}
		return nil, serr
	}
	return c, err
}

// Down takes the namespace away, and with it the container's ends of the
// links, and removes any host end still there. A namespace that is not there
// is not an error.
func Down(name string, links []Link) error {
	// Not netns.DeleteNamed: a file left with nothing mounted on it, by a
	// make that went wrong half way, is to be removed too.
	err := unix.Unmount(Path(name), unix.MNT_DETACH)
	if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("removing network namespace %s: %w", name, err)
	}
	if err := os.Remove(Path(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing network namespace %s: %w", name, err)
	}
	for _, l := range links {
		link, err := netlink.LinkByName(l.Tap)
		if err != nil {
			continue
		}
		// The kernel takes a veth away with its other end's namespace, a
		// moment after: it may have gone since it was found.
		if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
			var notFound netlink.LinkNotFoundError
			if !errors.As(err, &notFound) {
				return fmt.Errorf("removing %s: %w", l.Tap, err)
			}
		}
	}
	return nil
}
