// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func isNotFound(err error) bool {
	var nf netlink.LinkNotFoundError
	return errors.As(err, &nf)
}

// bridgeMAC is fixed: a bridge otherwise takes its lowest port's MAC, which
// changes as VMs come and go.
func bridgeMAC(name string) net.HardwareAddr {
	sum := sha256.Sum256([]byte("spawnah bridge " + name))
	mac := net.HardwareAddr(sum[:6])
	mac[0] = mac[0]&0xfe | 0x02 // unicast, locally administered
	return mac
}

// ensureBridge makes the bridge, with addr as the host's address on it; with
// none, the host has no address there and answers no ARP on it. It is
// labelled owner's, and one labelled another's is refused: its name clashes.
// A bridge with no label, made by an older spawnah, is taken.
func ensureBridge(name, owner string, addr netip.Prefix) error {
	// Two daemons that start together must not both find it unlabelled.
	unlock, err := lockBridge(name)
	if err != nil {
		return err
	}
	defer unlock()
	link, err := netlink.LinkByName(name)
	switch {
	case isNotFound(err):
		attrs := netlink.NewLinkAttrs()
		attrs.Name = name
		attrs.HardwareAddr = bridgeMAC(name)
		br := &netlink.Bridge{LinkAttrs: attrs}
		if err := netlink.LinkAdd(br); err != nil {
			return fmt.Errorf("creating bridge %s: %w", name, err)
		}
		link = br
	case err != nil:
		return err
	case link.Type() != "bridge":
		return fmt.Errorf("%s exists and is a %s, not a bridge", name, link.Type())
	case link.Attrs().Alias != "" && link.Attrs().Alias != owner:
		return fmt.Errorf("bridge %s is %s's, not %s's: the two networks' bridge names clash", name, link.Attrs().Alias, owner)
	}
	if owner != "" && link.Attrs().Alias != owner {
		if err := netlink.LinkSetAlias(link, owner); err != nil {
			return fmt.Errorf("labelling bridge %s: %w", name, err)
		}
		if got, err := BridgeOwner(name); err != nil || got != owner {
			return fmt.Errorf("bridge %s is labelled %q, not %s: %v", name, got, owner, err)
		}
	}

	// IPv4 only: a guest's router advertisement could otherwise give the host
	// an address and a default route.
	off := fmt.Sprintf("/proc/sys/net/ipv6/conf/%s/disable_ipv6", name)
	if err := os.WriteFile(off, []byte("1\n"), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("turning IPv6 off on bridge %s: %w", name, err)
	}

	// Link-local frames are learnt from before any rule can drop them, which
	// would let a guest spoof another's MAC.
	learn := fmt.Sprintf("/sys/class/net/%s/bridge/no_linklocal_learn", name)
	if err := os.WriteFile(learn, []byte("1\n"), 0o600); err != nil {
		return fmt.Errorf("bridge %s: turning off learning from link-local frames: %w", name, err)
	}

	arp := fmt.Sprintf("/proc/sys/net/ipv4/conf/%s/arp_ignore", name)
	if addr.IsValid() {
		// A bridge adopted from a switch that exited without taking it down
		// would otherwise go on ignoring ARP.
		if err := os.WriteFile(arp, []byte("0\n"), 0o600); err != nil {
			return fmt.Errorf("bridge %s: turning on ARP replies: %w", name, err)
		}
		a, err := netlink.ParseAddr(addr.String())
		if err != nil {
			return err
		}
		if err := netlink.AddrReplace(link, a); err != nil {
			return fmt.Errorf("addressing bridge %s: %w", name, err)
		}
	} else {
		// The host answers ARP for its other addresses on any interface
		// unless told not to.
		if err := os.WriteFile(arp, []byte("8\n"), 0o600); err != nil {
			return fmt.Errorf("bridge %s: turning off ARP replies: %w", name, err)
		}
		addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, a := range addrs {
			if err := netlink.AddrDel(link, &a); err != nil {
				return fmt.Errorf("bridge %s: removing %s: %w", name, a.IPNet, err)
			}
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bringing up bridge %s: %w", name, err)
	}
	return nil
}

// subnetFree refuses a subnet that overlaps an address already on another
// interface: another project's network, or a network the host is on.
func subnetFree(bridge string, subnet netip.Prefix) error {
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.IP.To4())
		ones, _ := a.Mask.Size()
		if !ok || ip.IsLoopback() {
			continue
		}
		other := netip.PrefixFrom(ip, ones).Masked()
		if !other.Overlaps(subnet) {
			continue
		}
		link, err := netlink.LinkByIndex(a.LinkIndex)
		if err != nil || link.Attrs().Name == bridge {
			continue
		}
		return hint.New(
			fmt.Sprintf("subnet %s overlaps %s on %s", subnet, other, link.Attrs().Name),
			"give the network a subnet nothing else on this host uses")
	}
	return nil
}

// bridgeLockDir holds a lock for each bridge being made or labelled.
var bridgeLockDir = "/run/spawnah"

func lockBridge(name string) (func(), error) {
	if err := os.MkdirAll(bridgeLockDir, 0o755); err != nil { //nolint:gosec // as the console sockets' directory
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(bridgeLockDir, ".bridge-"+name+".lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a bridge name spawnah made
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// BridgeOwner is the label of the bridge named: "" for none, or a bridge
// that is not there.
func BridgeOwner(name string) (string, error) {
	link, err := netlink.LinkByName(name)
	if isNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return link.Attrs().Alias, nil
}

func deleteBridge(name string) error {
	link, err := netlink.LinkByName(name)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if link.Type() != "bridge" {
		return fmt.Errorf("%s is a %s, not a bridge; leaving it alone", name, link.Type())
	}
	return netlink.LinkDel(link)
}

// AttachTap waits for a VM's tap device to appear, then joins it to the
// bridge and brings it up.
func AttachTap(ctx context.Context, tap, bridge string) error {
	// Both are waited for: the tap is made by vmspawn a moment after it
	// starts, and a bridge of the host's may be made late in its boot.
	wait := func(what string, err error) error {
		if !isNotFound(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not appear: %w", what, ctx.Err())
		case <-time.After(100 * time.Millisecond):
			return nil
		}
	}
	for {
		br, err := netlink.LinkByName(bridge)
		if err != nil {
			if err := wait("bridge "+bridge, err); err != nil {
				return err
			}
			continue
		}
		if br.Type() != "bridge" {
			return fmt.Errorf("%s is a %s, not a bridge", bridge, br.Type())
		}
		link, err := netlink.LinkByName(tap)
		if err != nil {
			if err := wait("tap "+tap, err); err != nil {
				return err
			}
			continue
		}
		if err := netlink.LinkSetMaster(link, br); err != nil {
			return fmt.Errorf("attaching %s to %s: %w", tap, bridge, err)
		}
		return netlink.LinkSetUp(link)
	}
}

// Card is the host's end of a guest's card and the bridge it belongs on.
type Card struct {
	Tap, Bridge string

	// failed is the last failure to put it back that was logged.
	failed string
}

// KeepOnBridges puts back on its bridge each tap that has come off it, looking
// every so often until ctx is done. A bridge that is removed and made again
// drops its taps, and so does NetworkManager when it activates one again.
// systemd-networkd drops one it was not told to leave alone.
func KeepOnBridges(ctx context.Context, cards []Card, every time.Duration, logf func(format string, args ...any)) {
	for {
		for i := range cards {
			c := &cards[i]
			back, err := c.rejoin()
			switch {
			case err != nil && err.Error() != c.failed:
				c.failed = err.Error()
				logf("%v; trying again", err)
			case back:
				logf("%s was on no bridge: it is back on %s", c.Tap, c.Bridge)
			}
			if err == nil {
				c.failed = ""
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// rejoin puts the tap back if it is on no bridge and its own is there. One on
// another bridge was moved by someone and is left alone. So is one that is
// down: tap-attach has not come to it yet, or someone set it down.
func (c *Card) rejoin() (bool, error) {
	tap, err := netlink.LinkByName(c.Tap)
	if err != nil {
		return false, ignoreNotFound(err)
	}
	if tap.Attrs().MasterIndex != 0 || tap.Attrs().Flags&net.FlagUp == 0 {
		return false, nil
	}
	br, err := netlink.LinkByName(c.Bridge)
	if err != nil {
		return false, ignoreNotFound(err)
	}
	if br.Type() != "bridge" {
		return false, nil
	}
	if err := netlink.LinkSetMaster(tap, br); err != nil {
		return false, fmt.Errorf("%s is on no bridge and cannot be put back on %s: %w", c.Tap, c.Bridge, err)
	}
	return true, nil
}

// Repair puts right what systemd-networkd did to guests that are running
// before it was told to leave them alone: it took their cards off their
// bridges, and gave each an address and a DHCP server's port. One that was
// moved to another bridge or set down is left alone, as KeepOnBridges does.
func Repair(cards []Card, logf func(format string, args ...any)) {
	for i := range cards {
		c := &cards[i]
		if err := c.dropAddresses(); err != nil {
			logf("%v", err)
		}
		back, err := c.rejoin()
		if back {
			logf("%s was on no bridge: it is back on %s", c.Tap, c.Bridge)
		}
		if err != nil {
			logf("%v", err)
		}
	}
}

// dropAddresses removes the IPv4 addresses of a card that is on its bridge or
// on none, where the host has no use for one. The card goes down and up again:
// networkd, told that a link is not its own, stops what it runs on it, a DHCP
// server and router advertisements, only when that goes down. The guest does
// not see it.
func (c *Card) dropAddresses() error {
	tap, err := netlink.LinkByName(c.Tap)
	if err != nil {
		return ignoreNotFound(err)
	}
	br, err := netlink.LinkByName(c.Bridge)
	if on := tap.Attrs().MasterIndex; err != nil || on != 0 && on != br.Attrs().Index || tap.Attrs().Flags&net.FlagUp == 0 {
		return ignoreNotFound(err)
	}
	addrs, err := netlink.AddrList(tap, netlink.FAMILY_V4)
	if err != nil || len(addrs) == 0 {
		return err
	}
	if err := errors.Join(netlink.LinkSetDown(tap), netlink.LinkSetUp(tap)); err != nil {
		return fmt.Errorf("%s: setting it down and up: %w", c.Tap, err)
	}
	for _, a := range addrs {
		// networkd may have been quicker.
		if err := netlink.AddrDel(tap, &a); err != nil && !errors.Is(err, syscall.EADDRNOTAVAIL) {
			return fmt.Errorf("%s: removing %s: %w", c.Tap, a.IPNet, err)
		}
	}
	return nil
}

func ignoreNotFound(err error) error {
	if isNotFound(err) {
		return nil
	}
	return err
}

// IsBridge reports an error unless name is a bridge on this host.
func IsBridge(name string) error {
	link, err := netlink.LinkByName(name)
	if isNotFound(err) {
		return fmt.Errorf("the host has no interface %s", name)
	}
	if err != nil {
		return err
	}
	if link.Type() != "bridge" {
		return fmt.Errorf("%s is a %s, not a bridge", name, link.Type())
	}
	return nil
}

// Where forwarding is switched, and where a network that needs it is recorded.
// Tests point both at a temporary directory.
var (
	ipForwardPath = "/proc/sys/net/ipv4/ip_forward"
	forwardDir    = "/run/spawnah/forward"
)

// enableForwarding turns on IPv4 routing for the host, which a network with a
// way out needs. Forwarding that was already on is left on. Forwarding that
// spawnah turned on is turned off once the last such network is gone.
func enableForwarding(bridge string) error {
	return withForwardLock(func() error { return enableForwardingLocked(bridge) })
}

func enableForwardingLocked(bridge string) error {
	if err := os.MkdirAll(forwardDir, 0o700); err != nil {
		return err
	}
	was, err := os.ReadFile(ipForwardPath)
	if err != nil {
		return err
	}
	turnedOn := strings.TrimSpace(string(was)) != "1"
	ours := filepath.Join(forwardDir, ".ours")
	if turnedOn {
		if err := os.WriteFile(ours, []byte("1\n"), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(ipForwardPath, []byte("1\n"), 0o600); err != nil {
			return errors.Join(err, os.Remove(ours))
		}
	}
	if err := os.WriteFile(filepath.Join(forwardDir, filepath.Base(bridge)), []byte("1\n"), 0o600); err != nil {
		if turnedOn {
			return errors.Join(err, os.WriteFile(ipForwardPath, []byte("0\n"), 0o600), os.Remove(ours))
		}
		return err
	}
	return nil
}

// releaseForwarding forgets that this network needed forwarding, and turns it
// off when spawnah was what turned it on and no network still needs it.
func releaseForwarding(bridge string) error {
	return withForwardLock(func() error { return releaseForwardingLocked(bridge) })
}

func releaseForwardingLocked(bridge string) error {
	_ = os.Remove(filepath.Join(forwardDir, filepath.Base(bridge)))
	if _, err := os.Stat(filepath.Join(forwardDir, ".ours")); err != nil {
		return nil
	}
	entries, err := os.ReadDir(forwardDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != ".ours" {
			return nil
		}
	}
	if err := os.WriteFile(ipForwardPath, []byte("0\n"), 0o600); err != nil {
		return err
	}
	return os.Remove(filepath.Join(forwardDir, ".ours"))
}

// withForwardLock serialises network units changing the host-wide forwarding
// switch and its ownership records.
func withForwardLock(fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(forwardDir), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(forwardDir+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN) //nolint:errcheck // closing the file releases it too
	return fn()
}
