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
	"time"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func isNotFound(err error) bool {
	var nf netlink.LinkNotFoundError
	return errors.As(err, &nf)
}

// bridgeMAC is a stable, locally administered address. Without one a bridge
// takes the lowest MAC of its ports, so it would change as VMs come and go.
func bridgeMAC(name string) net.HardwareAddr {
	sum := sha256.Sum256([]byte("spawnah bridge " + name))
	mac := net.HardwareAddr(sum[:6])
	mac[0] = mac[0]&0xfe | 0x02 // unicast, locally administered
	return mac
}

// ensureBridge creates the bridge if it is missing, gives it the gateway
// address and brings it up. An existing bridge is adopted with its ports, so
// a restarted daemon does not disconnect running VMs.
func ensureBridge(name string, gateway netip.Addr, bits int) error {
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
	}

	// The network is IPv4 only. Left on, IPv6 would give the bridge a
	// link-local address guests can reach, and let a guest's router
	// advertisement give the host an address and a default route.
	off := fmt.Sprintf("/proc/sys/net/ipv6/conf/%s/disable_ipv6", name)
	if err := os.WriteFile(off, []byte("1\n"), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("turning IPv6 off on bridge %s: %w", name, err)
	}

	addr, err := netlink.ParseAddr(fmt.Sprintf("%s/%d", gateway, bits))
	if err != nil {
		return err
	}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("addressing bridge %s: %w", name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bringing up bridge %s: %w", name, err)
	}
	return nil
}

// subnetFree refuses a subnet that overlaps an address already on another
// interface: another project's network, or a network the host is on. Two
// interfaces with one subnet leave the kernel with conflicting routes.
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
// bridge and brings it up. systemd-vmspawn creates the tap down and
// unattached shortly after it starts.
func AttachTap(ctx context.Context, tap, bridge string) error {
	br, err := netlink.LinkByName(bridge)
	if err != nil {
		return fmt.Errorf("bridge %s: %w", bridge, err)
	}
	for {
		link, err := netlink.LinkByName(tap)
		if err == nil {
			if err := netlink.LinkSetMaster(link, br); err != nil {
				return fmt.Errorf("attaching %s to %s: %w", tap, bridge, err)
			}
			return netlink.LinkSetUp(link)
		}
		if !isNotFound(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("tap %s did not appear: %w", tap, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// enableForwarding turns on IPv4 routing for the host, which a NAT network
// needs in both directions. It is left on at teardown: other software on the
// host may depend on it by then.
func enableForwarding() error {
	return os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o600)
}

// GuestMACs returns the MAC addresses the bridge has seen behind a tap, which
// are the guest's network cards. It is how a VM's DHCP lease is found without
// asking the guest.
func GuestMACs(tap string) ([]string, error) {
	link, err := netlink.LinkByName(tap)
	if err != nil {
		return nil, err
	}
	entries, err := netlink.NeighList(link.Attrs().Index, unix.AF_BRIDGE)
	if err != nil {
		return nil, err
	}
	own := link.Attrs().HardwareAddr.String()
	var macs []string
	for _, e := range entries {
		// Permanent entries are the tap's own address, not learned ones.
		if e.State&netlink.NUD_PERMANENT != 0 || e.HardwareAddr.String() == own {
			continue
		}
		macs = append(macs, e.HardwareAddr.String())
	}
	return macs, nil
}
