// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package ctnet

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// Networkd asks for a DHCP container's address and renews it: one for each
// such container, in its namespace, whether or not the host runs one.
const Networkd = "/usr/lib/systemd/systemd-networkd"

// Variables so that a test can stand in for the host.
var (
	// confDir holds a directory for each DHCP container, with networkd's
	// settings and the container's resolv.conf. SELinux lets networkd read what
	// is under /run/systemd/network, and write under /run/systemd/netif.
	confDir  = "/run/systemd/network/spawnah"
	stateDir = "/run/systemd/netif/spawnah"
	// uplinkResolvConf has the host's own DNS servers.
	uplinkResolvConf = "/run/systemd/resolve/resolv.conf"
	machineID        = "/etc/machine-id"
	// sysNet has how a bridge treats each of its ports.
	sysNet = "/sys/class/net"
)

// How long a start waits, each in its turn; its unit allows for all of it.
const (
	leaseWait = 30 * time.Second
	// With spanning tree a bridge passes nothing from a new port for twice its
	// forward delay, which is 15 seconds by default and 30 at most.
	bridgeWait = 65 * time.Second
	// The switch at the other end of a NIC moved in may do the same each time it
	// comes up, unseen from here. networkd asks after about 0, 2, 6, 14, 30 and
	// 62 seconds.
	nicLeaseWait = 75 * time.Second
)

// DHCPUnit is the service that keeps the lease of the container with that
// namespace. No unit of a project's has an "@" in its name.
func DHCPUnit(netns string) string { return "spawnah-dhcp@" + instance(netns) + ".service" }

func instance(netns string) string { return strings.TrimPrefix(netns, "spawnah-") }

// ResolvConf is the file a DHCP container has as its /etc/resolv.conf.
func ResolvConf(netns string) string {
	return filepath.Join(confDir, instance(netns), "resolv.conf")
}

// Runner runs a host command and returns its standard output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// StartDHCP has the DHCP link, if there is one, take its address from its
// network, and returns once it has. bin is spawnah's own path. How long it
// waits is up to the kind of link.
func StartDHCP(ctx context.Context, run Runner, bin, name string, links []Link, logf func(string, ...any)) error {
	i := slices.IndexFunc(links, func(l Link) bool { return l.DHCP })
	if i < 0 {
		return nil
	}
	l, ifname := links[i], links[i].Name(i)
	on := l.Parent + l.Bridge
	if l.Kind == KindBridge {
		if err := waitForwarding(ctx, l, ifname, logf); err != nil {
			return err
		}
	}
	wait := leaseWait
	if l.Kind == KindInterface {
		wait = nicLeaseWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	began := time.Now()
	settings, err := networkFile(name, ifname, l.Kind)
	if err != nil {
		return err
	}
	dir := filepath.Join(confDir, instance(name))
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // networkd reads it, and is not root
		return err
	}
	for file, content := range map[string]string{filepath.Join(dir, "00-dhcp.network"): settings, ResolvConf(name): ""} {
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil { //nolint:gosec // as above, and the container's users
			return err
		}
	}
	if _, err := run(ctx, "systemd-run", networkdArgs(name)...); err != nil {
		return fmt.Errorf("%s: starting %s: %w", ifname, DHCPUnit(name), err)
	}
	var lease Lease
	for {
		if lease, err = LeaseOf(ctx, name, ifname); err == nil && lease.settled {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: no DHCP server on %s gave it an address in %s", ifname, on, time.Since(began).Round(time.Second))
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err := clash(name, ifname, lease.Address); err != nil {
		return err
	}
	// Before the file is first written, so that no change is missed.
	if _, err := run(ctx, "systemd-run", watchArgs(bin, name, ifname, lease.index)...); err != nil {
		return fmt.Errorf("%s: watching its lease: %w", ifname, err)
	}
	logf("%s: %s by DHCP, %s on %s", ifname, lease.Address, l.Kind, on)
	return UpdateDNS(ctx, name, ifname, logf)
}

// waitForwarding waits until the host's bridge passes what its new port sends.
// Asking before that would be in vain, and networkd is slow to ask again.
func waitForwarding(ctx context.Context, l Link, ifname string, logf func(string, ...any)) error {
	ctx, cancel := context.WithTimeout(ctx, bridgeWait)
	defer cancel()
	began, said := time.Now(), false
	for {
		state, err := os.ReadFile(filepath.Join(sysNet, l.Tap, "brport/state"))
		if err != nil {
			return nil //nolint:nilerr // not known: asking for an address tells
		}
		switch strings.TrimSpace(string(state)) {
		case "3": // forwarding
			return nil
		case "1", "2": // listening, learning
			if !said {
				logf("%s: waiting for the spanning tree of %s to let it through", ifname, l.Bridge)
				said = true
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %s has passed nothing from it for %s: the bridge is down, or its spanning tree blocks the port", ifname, l.Bridge, time.Since(began).Round(time.Second))
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// StopDHCP stops what StartDHCP started, if anything was. The lease is not
// given up: the container has the same address at its next start.
func StopDHCP(ctx context.Context, run Runner, name string) error {
	dir := filepath.Join(confDir, instance(name))
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// A pattern, as one that matches no unit is no error.
	if _, err := run(ctx, "systemctl", "stop", "spawnah-dhcp*@"+instance(name)+".*"); err != nil {
		return fmt.Errorf("stopping %s: %w", DHCPUnit(name), err)
	}
	return os.RemoveAll(dir)
}

// networkFile has networkd ask for the interface's address and do nothing
// else. It leaves the address there when it stops or dies, so that a
// container outlives it, but takes it away when the lease ends: it may then be
// another's.
func networkFile(name, ifname, kind string) (string, error) {
	id := "ClientIdentifier=mac\n"
	if kind == KindIpvlan {
		// It has its NIC's MAC, as the host and every other ipvlan there do: it
		// is told apart by an ID of its own, and hears only what is sent to all
		// until it has its address.
		host, err := os.ReadFile(machineID)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256([]byte(strings.TrimSpace(string(host)) + " dhcp " + name))
		id = fmt.Sprintf("DUIDType=uuid\nDUIDRawData=%s\nIAID=1\nRequestBroadcast=yes\n", net.HardwareAddr(sum[:16]))
	}
	return fmt.Sprintf(`[Match]
Name=%s

[Network]
DHCP=ipv4
IPv6AcceptRA=no
ConfigureWithoutCarrier=yes
KeepConfiguration=dynamic-on-stop

[DHCPv4]
%sHostname=%s
UseHostname=no
RouteMetric=%d
RoutesToDNS=no
`, ifname, id, instance(name), hostMetric), nil
}

// networkdArgs run networkd in the container's namespace as a unit that goes
// when it stops. It sees none of the host's /run, so neither the bus nor
// resolved nor the host's networkd, and none of the host's settings for one.
// Its user is its own, not the one of the host's networkd or of another
// container's: processes of one user may signal each other. A PID namespace
// would do too, but networkd answers no caller from outside of it.
func networkdArgs(name string) []string {
	// A user's name has at most 31 characters.
	user := fmt.Sprintf("spawnah-%x", sha256.Sum256([]byte(name)))[:24]
	conf, state := filepath.Join(confDir, instance(name)), filepath.Join(stateDir, instance(name))
	args := []string{"--unit=" + DHCPUnit(name), "--quiet", "--collect", "--service-type=notify",
		"--description=DHCP for container " + instance(name)}
	for _, p := range []string{
		"DynamicUser=yes",
		"User=" + user,
		"AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW",
		"CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW",
		"NetworkNamespacePath=" + Path(name),
		"RuntimeDirectory=" + strings.TrimPrefix(state, "/run/"),
		"TemporaryFileSystem=/run:ro /etc/systemd:ro /usr/lib/systemd/network:ro",
		"BindPaths=" + state + ":/run/systemd/netif",
		"BindReadOnlyPaths=" + conf + ":/run/systemd/network /run/systemd/journal /run/systemd/notify",
		"InaccessiblePaths=-/var/lib/systemd/network -/usr/local/lib/systemd/network",
		"Restart=always",
		"RestartSec=1",
		"FileDescriptorStoreMax=512",
		"StartLimitIntervalSec=0",
		// networkd takes a /sys it can write to as a sign of udev, and waits
		// for it.
		"ProtectKernelTunables=yes",
		"LockPersonality=yes",
		"MemoryDenyWriteExecute=yes",
		"NoNewPrivileges=yes",
		"PrivateDevices=yes",
		"PrivateTmp=yes",
		"ProtectClock=yes",
		"ProtectControlGroups=yes",
		"ProtectHome=yes",
		"ProtectHostname=yes",
		"ProtectKernelLogs=yes",
		"ProtectKernelModules=yes",
		"ProtectProc=invisible",
		"ProtectSystem=strict",
		"RestrictAddressFamilies=AF_UNIX AF_NETLINK AF_INET AF_INET6 AF_PACKET",
		"RestrictNamespaces=yes",
		"RestrictRealtime=yes",
		"RestrictSUIDSGID=yes",
		"SystemCallArchitectures=native",
		"SystemCallErrorNumber=EPERM",
		"SystemCallFilter=@system-service",
	} {
		args = append(args, "--property="+p)
	}
	return append(args, Networkd)
}

// watchArgs have systemd run ct-dns each time networkd notes a change of the
// interface, whose file is named by its index.
func watchArgs(bin, name, ifname string, index int) []string {
	return []string{"--unit=spawnah-dhcp-dns@" + instance(name), "--quiet", "--collect",
		"--description=DNS servers of container " + instance(name),
		// By default it is before paths.target, which a host shutting down stops
		// after the container, and the container's stop waits for this one's.
		"--path-property=DefaultDependencies=no",
		"--path-property=PathChanged=" + filepath.Join(stateDir, instance(name), "links", fmt.Sprint(index)),
		"--property=StartLimitIntervalSec=0",
		bin, "internal", "ct-dns", "--netns", name, "--interface", ifname}
}

// Lease is what a DHCP server gave an interface.
type Lease struct {
	Address netip.Prefix
	DNS     []netip.Addr

	index int
	// settled is set once its routes are there too.
	settled bool
}

// LeaseOf asks a container's networkd what the interface has now. Any user
// may ask.
func LeaseOf(ctx context.Context, name, ifname string) (Lease, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", filepath.Join(stateDir, instance(name), "io.systemd.Network"))
	if err != nil {
		return Lease{}, err
	}
	defer c.Close()
	if end, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(end)
	}
	call, err := json.Marshal(map[string]any{"method": "io.systemd.Network.Link.Describe",
		"parameters": map[string]string{"InterfaceName": ifname}})
	if err != nil {
		return Lease{}, err
	}
	if _, err := c.Write(append(call, 0)); err != nil {
		return Lease{}, err
	}
	data, err := bufio.NewReader(io.LimitReader(c, 1<<20)).ReadBytes(0)
	if err != nil {
		return Lease{}, fmt.Errorf("networkd's answer: %w", err)
	}
	type entry struct{ AddressString, ConfigSource string }
	var reply struct {
		Error      string `json:"error"`
		Parameters struct {
			Interface struct {
				Index               int
				AdministrativeState string
				DNS                 []entry
				Addresses           []struct {
					entry
					PrefixLength int
				}
			}
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data[:len(data)-1], &reply); err != nil {
		return Lease{}, fmt.Errorf("networkd's answer: %w", err)
	}
	if reply.Error != "" {
		return Lease{}, fmt.Errorf("networkd: %s", reply.Error)
	}
	in := reply.Parameters.Interface
	l := Lease{index: in.Index}
	for _, a := range in.Addresses {
		if ip, err := netip.ParseAddr(a.AddressString); err == nil && a.ConfigSource == "DHCPv4" {
			l.Address = netip.PrefixFrom(ip, a.PrefixLength)
		}
	}
	for _, s := range in.DNS {
		if ip, err := netip.ParseAddr(s.AddressString); err == nil && s.ConfigSource == "DHCPv4" {
			l.DNS = append(l.DNS, ip)
		}
	}
	l.settled = l.Address.IsValid() && in.AdministrativeState == "configured"
	return l, nil
}

// UpdateDNS writes the DNS servers of the lease to the container's
// resolv.conf. With none in it they are the host's, if there is a way out to
// reach them by. With no lease it leaves the file alone.
func UpdateDNS(ctx context.Context, name, ifname string, logf func(string, ...any)) error {
	lease, err := LeaseOf(ctx, name, ifname)
	if err != nil {
		return err
	}
	if !lease.Address.IsValid() {
		return nil
	}
	var content string
	for _, ip := range lease.DNS {
		content += "nameserver " + ip.String() + "\n"
	}
	if content == "" {
		out, err := wayOut(name)
		if err != nil {
			return err
		}
		if out {
			host, err := os.ReadFile(uplinkResolvConf)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			content = string(host)
		}
	}
	path := ResolvConf(name)
	was, err := os.ReadFile(path) //nolint:gosec // built from the namespace's name
	if err != nil || string(was) == content {
		return err
	}
	logf("%s: DNS servers %v", ifname, lease.DNS)
	// Written in place: the container has this very file mounted.
	return os.WriteFile(path, []byte(content), 0o644) //nolint:gosec // the container's users read it
}

// inside is the namespace of that name, to look at.
func inside(name string) (*netlink.Handle, error) {
	ns, err := netns.GetFromPath(Path(name))
	if err != nil {
		return nil, fmt.Errorf("network namespace %s: %w", name, err)
	}
	defer ns.Close()
	return netlink.NewHandleAt(ns)
}

func wayOut(name string) (bool, error) {
	h, err := inside(name)
	if err != nil {
		return false, err
	}
	defer h.Close()
	routes, err := h.RouteList(nil, netlink.FAMILY_V4)
	return slices.ContainsFunc(routes, isDefault), err
}

// clash refuses an address in the subnet of another of the container's
// interfaces: up refuses a fixed one, and a lease is known only now.
func clash(name, ifname string, leased netip.Prefix) error {
	h, err := inside(name)
	if err != nil {
		return err
	}
	defer h.Close()
	links, err := h.LinkList()
	if err != nil {
		return err
	}
	for _, link := range links {
		other := link.Attrs().Name
		if other == ifname || other == "lo" {
			continue
		}
		addrs, err := h.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.IPNet.String()); err == nil && p.Overlaps(leased) {
				return fmt.Errorf("%s: DHCP gave it %s, which overlaps the network %s is on (%s)", ifname, leased, other, p.Masked())
			}
		}
	}
	return nil
}
