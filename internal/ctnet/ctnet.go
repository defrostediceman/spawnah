// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package ctnet makes the network namespace a container runs in when it has
// interfaces of its own: one veth per spec's network, the host's end a port
// of the network's bridge and the container's end configured from the
// network's DHCP server; and at most one on a network of the host's, with an
// address of its own. A container runs one program and nothing in it asks
// for an address, so it is asked for here, before the program starts.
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

// The kinds of link.
const (
	// KindNetwork is a veth on one of the spec's networks, addressed by
	// its DHCP server.
	KindNetwork = "network"
	// KindBridge is a veth on a bridge of the host's.
	KindBridge = "bridge"
	// KindMacvlan and KindIpvlan are made on a NIC of the host's, Parent.
	KindMacvlan = "macvlan"
	KindIpvlan  = "ipvlan"
	// KindInterface is the host's NIC Parent itself, moved into the
	// namespace. The kernel gives it back to the host when the namespace
	// goes.
	KindInterface = "interface"
)

// Link is one of the container's interfaces.
type Link struct {
	Kind string
	// Tap is a veth's host end, made a port of Bridge.
	Tap    string
	Bridge string
	// Parent is the host's NIC for the other kinds.
	Parent string
	// MAC is the container's end's address; an ipvlan and a moved NIC keep
	// their own.
	MAC string
	// IP, if valid, is the address reserved on a network, which is waited
	// for.
	IP netip.Addr
	// Address is the fixed address of the other kinds, and Gateway, if
	// valid, their default route.
	Address netip.Prefix
	Gateway netip.Addr
}

// ParseLink reads a link given as String writes it.
func ParseLink(s string) (Link, error) {
	var l Link
	for _, field := range strings.Split(s, ",") {
		key, value, ok := strings.Cut(field, "=")
		if !ok || value == "" {
			return Link{}, fmt.Errorf("link %q: want KEY=VALUE pairs, comma separated", s)
		}
		var err error
		switch key {
		case "kind":
			l.Kind = value
		case "tap":
			l.Tap = value
		case "bridge":
			l.Bridge = value
		case "parent":
			l.Parent = value
		case "mac":
			_, err = net.ParseMAC(value)
			l.MAC = value
		case "ip":
			l.IP, err = netip.ParseAddr(value)
		case "address":
			l.Address, err = netip.ParsePrefix(value)
		case "gateway":
			l.Gateway, err = netip.ParseAddr(value)
		default:
			err = fmt.Errorf("unknown key %q", key)
		}
		if err != nil {
			return Link{}, fmt.Errorf("link %q: %w", s, err)
		}
	}
	var missing bool
	switch l.Kind {
	case KindNetwork:
		missing = l.Tap == "" || l.Bridge == "" || l.MAC == ""
	case KindBridge:
		missing = l.Tap == "" || l.Bridge == "" || l.MAC == "" || !l.Address.IsValid()
	case KindMacvlan:
		missing = l.Parent == "" || l.MAC == "" || !l.Address.IsValid()
	case KindIpvlan, KindInterface:
		missing = l.Parent == "" || !l.Address.IsValid()
	default:
		return Link{}, fmt.Errorf("link %q: unknown kind %q", s, l.Kind)
	}
	if missing {
		return Link{}, fmt.Errorf("link %q: something a %s link needs is missing", s, l.Kind)
	}
	return l, nil
}

// String is the form ParseLink reads.
func (l Link) String() string {
	fields := []string{"kind=" + l.Kind}
	add := func(key, value string) {
		if value != "" {
			fields = append(fields, key+"="+value)
		}
	}
	add("tap", l.Tap)
	add("bridge", l.Bridge)
	add("parent", l.Parent)
	add("mac", l.MAC)
	if l.IP.IsValid() {
		add("ip", l.IP.String())
	}
	if l.Address.IsValid() {
		add("address", l.Address.String())
	}
	if l.Gateway.IsValid() {
		add("gateway", l.Gateway.String())
	}
	return strings.Join(fields, ",")
}

// Name is the container's end of the i'th link, as the program sees it. A
// NIC moved in keeps its name, which it goes back to the host with.
func (l Link) Name(i int) string {
	if l.Kind == KindInterface {
		return l.Parent
	}
	return fmt.Sprintf("eth%d", i)
}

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
	var mac net.HardwareAddr
	if l.MAC != "" {
		var err error
		if mac, err = net.ParseMAC(l.MAC); err != nil {
			return err
		}
	}
	switch l.Kind {
	case KindNetwork, KindBridge:
		veth := &netlink.Veth{
			LinkAttrs: netlink.LinkAttrs{Name: l.Tap},
			PeerName:  l.Name(i), PeerHardwareAddr: mac, PeerNamespace: netlink.NsFd(int(ns)),
		}
		if err := netlink.LinkAdd(veth); err != nil {
			return fmt.Errorf("making %s: %w", l.Tap, err)
		}
		if err := waitLink(ctx, l.Bridge, "bridge"); err != nil {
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
	case KindMacvlan, KindIpvlan:
		if err := waitLink(ctx, l.Parent, ""); err != nil {
			return err
		}
		parent, err := netlink.LinkByName(l.Parent)
		if err != nil {
			return err
		}
		attrs := netlink.LinkAttrs{Name: l.Name(i), ParentIndex: parent.Attrs().Index,
			HardwareAddr: mac, Namespace: netlink.NsFd(int(ns))}
		// Bridge mode, so that what else is on the NIC in that mode, the
		// host's own macvlan for instance, reaches it; L2, so that it is on
		// the NIC's network as itself, under the NIC's MAC.
		var link netlink.Link = &netlink.Macvlan{LinkAttrs: attrs, Mode: netlink.MACVLAN_MODE_BRIDGE}
		if l.Kind == KindIpvlan {
			link = &netlink.IPVlan{LinkAttrs: attrs, Mode: netlink.IPVLAN_MODE_L2}
		}
		if err := netlink.LinkAdd(link); err != nil {
			return fmt.Errorf("making a %s on %s: %w", l.Kind, l.Parent, err)
		}
	case KindInterface:
		// A NIC that was in a namespace that went a moment ago is on its way
		// back to the host.
		if err := waitLink(ctx, l.Parent, ""); err != nil {
			return err
		}
		nic, err := netlink.LinkByName(l.Parent)
		if err != nil {
			return err
		}
		if err := netlink.LinkSetNsFd(nic, int(ns)); err != nil {
			return fmt.Errorf("moving %s in: %w", l.Parent, err)
		}
	}
	inner, err := h.LinkByName(l.Name(i))
	if err != nil {
		return err
	}
	return h.LinkSetUp(inner)
}

// waitLink waits for an interface of the host's, of the type if one is
// given: a network's bridge, which its daemon makes as it starts, or one the
// host makes late in its boot.
func waitLink(ctx context.Context, name, typ string) error {
	for {
		link, err := netlink.LinkByName(name)
		if err == nil {
			if typ != "" && link.Type() != typ {
				return fmt.Errorf("%s is a %s, not a %s", name, link.Type(), typ)
			}
			return nil
		}
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not appear: %w", name, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// configure sets the link's address: its own, or the one the network gives it.
func configure(ctx context.Context, h *netlink.Handle, ns netns.NsHandle, i int, l Link, logf func(string, ...any)) error {
	if l.Kind != KindNetwork {
		return configureFixed(h, i, l, logf)
	}
	var ack *dhcpv4.DHCPv4
	var ip netip.Addr
	for {
		lease, err := request(ctx, ns, l.Name(i))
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
	var gw netip.Addr
	if routers := ack.Router(); len(routers) > 0 {
		gw, _ = netip.AddrFromSlice(routers[0].To4())
	}
	logf("%s: %s/%d on bridge %s", l.Name(i), ip, bits, l.Bridge)
	return setAddress(h, l.Name(i), netip.PrefixFrom(ip, bits), gw, 100+i)
}

// configureFixed sets a link's own address and default route. Its route is
// preferred to the spec's networks'.
func configureFixed(h *netlink.Handle, i int, l Link, logf func(string, ...any)) error {
	where := l.Parent
	if l.Kind == KindBridge {
		where = l.Bridge
	}
	if l.Kind == KindInterface {
		logf("%s: %s, the host's NIC", l.Name(i), l.Address)
	} else {
		logf("%s: %s, %s on %s", l.Name(i), l.Address, l.Kind, where)
	}
	return setAddress(h, l.Name(i), l.Address, l.Gateway, 50)
}

// setAddress puts an address on an interface in the namespace, and a default
// route through gw, if it is valid, with the metric.
func setAddress(h *netlink.Handle, name string, addr netip.Prefix, gw netip.Addr, metric int) error {
	link, err := h.LinkByName(name)
	if err != nil {
		return err
	}
	ipnet := &net.IPNet{IP: addr.Addr().AsSlice(), Mask: net.CIDRMask(addr.Bits(), 32)}
	if err := h.AddrAdd(link, &netlink.Addr{IPNet: ipnet}); err != nil {
		return fmt.Errorf("%s: setting %s: %w", name, addr, err)
	}
	if gw.IsValid() {
		route := &netlink.Route{LinkIndex: link.Attrs().Index, Gw: gw.AsSlice(), Priority: metric}
		if err := h.RouteAdd(route); err != nil {
			return fmt.Errorf("%s: default route through %s: %w", name, gw, err)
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
	if err := giveBack(name); err != nil {
		return err
	}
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
		if l.Tap == "" {
			// A macvlan or an ipvlan goes with the namespace, and a NIC
			// goes back to the host.
			continue
		}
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

// giveBack moves every NIC of the host's that is in the namespace back to
// the host's. The kernel would give a physical one back when the namespace
// goes, but it deletes a virtual one, a VLAN or a bond for instance, with the
// namespace. What spawnah made there itself is left to go with it. It is
// found in the namespace, not from the links: the unit that stops a
// container may no longer have them.
func giveBack(name string) error {
	ns, err := netns.GetFromPath(Path(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("network namespace %s: %w", name, err)
	}
	defer ns.Close()
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		// A file with no namespace mounted on it.
		return nil //nolint:nilerr // nothing in it to give back
	}
	defer h.Close()
	links, err := h.LinkList()
	if err != nil {
		return fmt.Errorf("network namespace %s: %w", name, err)
	}
	for _, link := range links {
		switch link.Type() {
		case "veth", "macvlan", "ipvlan":
			continue
		// Every namespace has one of these for each tunnel module the host
		// has loaded, its own, which cannot leave it.
		case "ipip", "sit", "gre", "gretap", "erspan", "ip6tnl", "ip6gre", "ip6gretap", "ip6erspan", "vti", "vti6":
			continue
		}
		if link.Attrs().Name == "lo" {
			continue
		}
		// Down first, and without the container's address, so that it goes
		// back as the host had it before.
		_ = h.LinkSetDown(link)
		if addrs, err := h.AddrList(link, netlink.FAMILY_ALL); err == nil {
			for _, a := range addrs {
				_ = h.AddrDel(link, &a)
			}
		}
		// One that cannot leave its namespace, of a kind not listed above,
		// was made there and goes with it.
		if err := h.LinkSetNsPid(link, 1); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("giving %s back to the host: %w", link.Attrs().Name, err)
		}
	}
	return nil
}
