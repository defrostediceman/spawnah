// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package ctnet makes the network namespace for a container with interfaces of
// its own.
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
	"slices"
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
	// KindSwitch is a veth on a switch network, which gives out no address.
	KindSwitch = "switch"
	// KindBridge is a veth on a bridge of the host's.
	KindBridge = "bridge"
	// KindMacvlan and KindIpvlan are made on a NIC of the host's, Parent.
	KindMacvlan = "macvlan"
	KindIpvlan  = "ipvlan"
	// KindInterface is the host's NIC Parent itself, moved into the
	// namespace.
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
	// DHCP is set for one of them that has neither: see StartDHCP.
	DHCP bool
}

// dhcp is given as the address of a link with DHCP.
const dhcp = "dhcp"

// hostMetric has the default route through the host's network preferred to the
// spec's networks'.
const hostMetric = 50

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
			if l.DHCP = value == dhcp; !l.DHCP {
				l.Address, err = netip.ParsePrefix(value)
			}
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
	addressed := l.Address.IsValid() || l.DHCP && !l.Gateway.IsValid()
	switch l.Kind {
	case KindNetwork:
		missing = l.Tap == "" || l.Bridge == "" || l.MAC == ""
	case KindSwitch:
		missing = l.Tap == "" || l.Bridge == "" || l.MAC == "" || l.IP.IsValid()
	case KindBridge:
		missing = l.Tap == "" || l.Bridge == "" || l.MAC == "" || !addressed
	case KindMacvlan:
		missing = l.Parent == "" || l.MAC == "" || !addressed
	case KindIpvlan, KindInterface:
		missing = l.Parent == "" || !addressed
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
	if l.DHCP {
		add("address", dhcp)
	}
	if l.Gateway.IsValid() {
		add("gateway", l.Gateway.String())
	}
	return strings.Join(fields, ",")
}

// Name is the container's end of the i'th link, as the program sees it.
func (l Link) Name(i int) string {
	if l.Kind == KindInterface {
		return l.Parent
	}
	return fmt.Sprintf("eth%d", i)
}

// Up makes the namespace with the links, replacing any leftover, and waits for
// each link's address, but for a DHCP one's.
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
		// The thread is in the wrong namespace: never unlocking it makes the
		// runtime end it.
		runtime.LockOSThread()
		return 0, serr
	}
	return ns, err
}

// openUp sets, in the namespace the calling thread is in, what an
// unprivileged program may do there.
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

// onceGone does what the kernel refuses while a link of a container that
// stopped a moment ago is on its way out: a NIC takes no ipvlan while it has a
// macvlan, nor the other way round, nor one address or MAC twice.
func onceGone(ctx context.Context, do func() error) error {
	for end := time.Now().Add(5 * time.Second); ; {
		err := do()
		if !errors.Is(err, unix.EBUSY) && !errors.Is(err, unix.EADDRINUSE) || time.Now().After(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(50 * time.Millisecond):
		}
	}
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
	case KindNetwork, KindSwitch, KindBridge:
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
		// Bridge mode reaches other macvlans on the NIC, such as the host's
		// own.
		var link netlink.Link = &netlink.Macvlan{LinkAttrs: attrs, Mode: netlink.MACVLAN_MODE_BRIDGE}
		if l.Kind == KindIpvlan {
			link = &netlink.IPVlan{LinkAttrs: attrs, Mode: netlink.IPVLAN_MODE_L2}
		}
		if err := onceGone(ctx, func() error { return netlink.LinkAdd(link) }); err != nil {
			return fmt.Errorf("making a %s on %s: %w", l.Kind, l.Parent, err)
		}
	case KindInterface:
		// up refused a NIC the host needs. The host may have come to need it
		// since, and a start looks again before taking it.
		if why := HostNICHeld(l.Parent); why != "" {
			return fmt.Errorf("interface %s: %s, and the container would take it from the host", l.Parent, why)
		}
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
	return onceGone(ctx, func() error { return h.LinkSetUp(inner) })
}

// HostNICHeld says why the host needs the NIC: it is a port of a bridge or a
// bond, or the host's default route goes through it. A missing NIC is not a
// reason; the move fails on its own.
func HostNICHeld(name string) string {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return ""
	}
	if link.Attrs().MasterIndex != 0 {
		return "it is a port of a bridge or a bond of the host's"
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_ALL)
	if err != nil {
		return ""
	}
	if slices.ContainsFunc(routes, isDefault) {
		return "the host's default route goes through it"
	}
	return ""
}

func isDefault(r netlink.Route) bool {
	return r.Dst == nil || r.Dst.IP.IsUnspecified() && maskZero(r.Dst.Mask)
}

func maskZero(mask net.IPMask) bool {
	for _, b := range mask {
		if b != 0 {
			return false
		}
	}
	return true
}

// waitLink waits for a host interface, of type typ if given, which may appear
// late in boot.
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

func configure(ctx context.Context, h *netlink.Handle, ns netns.NsHandle, i int, l Link, logf func(string, ...any)) error {
	if l.Kind == KindSwitch {
		logf("%s: on switch %s, with no address", l.Name(i), l.Bridge)
		return nil
	}
	if l.DHCP {
		return nil
	}
	if l.Kind != KindNetwork {
		return configureFixed(ctx, h, i, l, logf)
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
		// Reservations are read every few seconds, so a new container may be
		// answered before its own is known.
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
	return setAddress(ctx, h, l.Name(i), netip.PrefixFrom(ip, bits), gw, 100+i)
}

func configureFixed(ctx context.Context, h *netlink.Handle, i int, l Link, logf func(string, ...any)) error {
	where := l.Parent
	if l.Kind == KindBridge {
		where = l.Bridge
	}
	if l.Kind == KindInterface {
		logf("%s: %s, the host's NIC", l.Name(i), l.Address)
	} else {
		logf("%s: %s, %s on %s", l.Name(i), l.Address, l.Kind, where)
	}
	return setAddress(ctx, h, l.Name(i), l.Address, l.Gateway, hostMetric)
}

func setAddress(ctx context.Context, h *netlink.Handle, name string, addr netip.Prefix, gw netip.Addr, metric int) error {
	link, err := h.LinkByName(name)
	if err != nil {
		return err
	}
	ipnet := &net.IPNet{IP: addr.Addr().AsSlice(), Mask: net.CIDRMask(addr.Bits(), 32)}
	if err := onceGone(ctx, func() error { return h.AddrAdd(link, &netlink.Addr{IPNet: ipnet}) }); err != nil {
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
// links, and removes any host end still there.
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

// giveBack returns the host's NICs from the namespace, found there rather than
// from the links: the kernel would delete a virtual one, such as a VLAN.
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
