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

	// A bridge learns which port a MAC is on from the frames it sees, and
	// frames to the link-local group addresses are learnt from before any
	// rule can drop them: a guest sending one in another's MAC would have
	// the other's traffic sent to it. With this the bridge does not learn
	// from them.
	learn := fmt.Sprintf("/sys/class/net/%s/bridge/no_linklocal_learn", name)
	if err := os.WriteFile(learn, []byte("1\n"), 0o600); err != nil {
		return fmt.Errorf("bridge %s: turning off learning from link-local frames: %w", name, err)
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
	// Both are waited for: the tap is made by vmspawn a moment after it
	// starts, and a bridge of the host's may be made late in its boot. A
	// failure here stops the VM that has just started, so it is not one to
	// report early.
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

// enableForwarding turns on IPv4 routing for the host, which a network
// with a way out needs in both directions. It is left on at teardown: other software on the
// host may depend on it by then.
func enableForwarding() error {
	return os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o600)
}
