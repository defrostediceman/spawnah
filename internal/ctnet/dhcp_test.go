// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package ctnet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
)

// fakeNetworkd answers as a container's networkd does, with the interface
// that answer holds; none runs until the first call of run for it.
type fakeNetworkd struct {
	answer atomic.Pointer[string]
	calls  []string
}

const (
	noLease = `{"Index":2,"AdministrativeState":"configuring","Addresses":[{"AddressString":"fe80::1","PrefixLength":64,"ConfigSource":"foreign"}]}`
	// The address comes before its routes.
	halfway = `{"Index":2,"AdministrativeState":"configuring","Addresses":[{"AddressString":"192.168.20.7","PrefixLength":24,"ConfigSource":"DHCPv4"}]}`
	leased  = `{"Index":2,"AdministrativeState":"configured","Addresses":[{"AddressString":"fe80::1","PrefixLength":64,"ConfigSource":"foreign"},` +
		`{"AddressString":"192.168.20.7","PrefixLength":24,"ConfigSource":"DHCPv4"}],"DNS":[{"AddressString":"192.168.20.1","ConfigSource":"DHCPv4"},` +
		`{"AddressString":"9.9.9.9","ConfigSource":"static"},{"AddressString":"1.1.1.1","ConfigSource":"DHCPv4"}]}`
)

func newFakeNetworkd(t *testing.T) *fakeNetworkd {
	t.Helper()
	dir := t.TempDir()
	was := []string{confDir, stateDir, uplinkResolvConf, machineID, sysNet}
	t.Cleanup(func() {
		confDir, stateDir, uplinkResolvConf, machineID, sysNet = was[0], was[1], was[2], was[3], was[4]
	})
	sysNet = filepath.Join(dir, "net")
	confDir, stateDir = filepath.Join(dir, "conf"), filepath.Join(dir, "state")
	uplinkResolvConf, machineID = filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "machine-id")
	must(t, os.WriteFile(uplinkResolvConf, []byte("nameserver 10.0.0.53\n"), 0o600))
	must(t, os.WriteFile(machineID, []byte("0123456789abcdef0123456789abcdef\n"), 0o600))
	return &fakeNetworkd{}
}

func (f *fakeNetworkd) set(answer string) { f.answer.Store(&answer) }

// listen serves the varlink socket of the container with that namespace.
func (f *fakeNetworkd) listen(t *testing.T, name string) {
	t.Helper()
	dir := filepath.Join(stateDir, instance(name))
	must(t, os.MkdirAll(dir, 0o755))
	ln, err := net.Listen("unix", filepath.Join(dir, "io.systemd.Network"))
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			call, _ := bufio.NewReader(c).ReadString(0)
			if strings.Contains(call, `"io.systemd.Network.Link.Describe"`) && strings.Contains(call, `"InterfaceName":"eth0"`) {
				fmt.Fprintf(c, `{"parameters":{"Interface":%s}}`+"\x00", *f.answer.Load())
			} else {
				fmt.Fprint(c, `{"error":"io.systemd.Network.Link.InterfaceNotFound"}`+"\x00")
			}
			_ = c.Close()
		}
	}()
}

func (f *fakeNetworkd) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	return nil, nil
}

func TestLeaseOf(t *testing.T) {
	f := newFakeNetworkd(t)
	if _, err := LeaseOf(t.Context(), "spawnah-lab-web", "eth0"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("with no networkd: %v", err)
	}
	f.listen(t, "spawnah-lab-web")
	f.set(noLease)
	if l, err := LeaseOf(t.Context(), "spawnah-lab-web", "eth0"); err != nil || l.Address.IsValid() || l.settled {
		t.Errorf("before the lease: %+v, %v", l, err)
	}
	f.set(halfway)
	if l, err := LeaseOf(t.Context(), "spawnah-lab-web", "eth0"); err != nil || !l.Address.IsValid() || l.settled {
		t.Errorf("before its routes: %+v, %v", l, err)
	}
	f.set(leased)
	l, err := LeaseOf(t.Context(), "spawnah-lab-web", "eth0")
	want := []netip.Addr{netip.MustParseAddr("192.168.20.1"), netip.MustParseAddr("1.1.1.1")}
	if err != nil || l.Address != netip.MustParsePrefix("192.168.20.7/24") || !slices.Equal(l.DNS, want) || !l.settled || l.index != 2 {
		t.Errorf("lease: %+v, %v", l, err)
	}
	if _, err := LeaseOf(t.Context(), "spawnah-lab-web", "eth9"); err == nil || !strings.Contains(err.Error(), "InterfaceNotFound") {
		t.Errorf("an interface it has not: %v", err)
	}
}

func TestDHCPNetworkFile(t *testing.T) {
	newFakeNetworkd(t)
	file := func(name, kind string) string {
		s, err := networkFile(name, "eth1", kind)
		must(t, err)
		return s
	}
	want := func(id string) string {
		return `[Match]
Name=eth1

[Network]
DHCP=ipv4
IPv6AcceptRA=no
ConfigureWithoutCarrier=yes
KeepConfiguration=dynamic-on-stop

[DHCPv4]
` + id + `Hostname=lab-web
UseHostname=no
RouteMetric=50
RoutesToDNS=no
`
	}
	web := file("spawnah-lab-web", KindIpvlan)
	if w := want("DUIDType=uuid\nDUIDRawData=81:ba:d5:cf:a8:1a:8d:cd:70:64:a7:a4:38:50:df:dc\nIAID=1\nRequestBroadcast=yes\n"); web != w {
		t.Errorf("an ipvlan's:\n%s\nnot:\n%s", web, w)
	}
	// The same at each start, and another container's another.
	id := func(s string) string { _, after, _ := strings.Cut(s, "DUIDRawData="); return after[:47] }
	if web != file("spawnah-lab-web", KindIpvlan) || id(web) == id(file("spawnah-lab-db", KindIpvlan)) || strings.Count(id(web), ":") != 15 {
		t.Errorf("ID %s", id(web))
	}
	// A macvlan has a MAC of its own to go by.
	if s, w := file("spawnah-lab-web", KindMacvlan), want("ClientIdentifier=mac\n"); s != w {
		t.Errorf("a macvlan's:\n%s\nnot:\n%s", s, w)
	}
}

// All that keeps the container's networkd off the host, and going.
func TestNetworkdArgs(t *testing.T) {
	want := strings.Split(`--unit=spawnah-dhcp@lab-web.service
--quiet
--collect
--service-type=notify
--description=DHCP for container lab-web
--property=DynamicUser=yes
--property=User=spawnah-2ec12ad5e53927a0
--property=AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW
--property=CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW
--property=NetworkNamespacePath=/run/netns/spawnah-lab-web
--property=RuntimeDirectory=systemd/netif/spawnah/lab-web
--property=TemporaryFileSystem=/run:ro /etc/systemd:ro /usr/lib/systemd/network:ro
--property=BindPaths=/run/systemd/netif/spawnah/lab-web:/run/systemd/netif
--property=BindReadOnlyPaths=/run/systemd/network/spawnah/lab-web:/run/systemd/network /run/systemd/journal /run/systemd/notify
--property=InaccessiblePaths=-/var/lib/systemd/network -/usr/local/lib/systemd/network
--property=Restart=always
--property=RestartSec=1
--property=FileDescriptorStoreMax=512
--property=StartLimitIntervalSec=0
--property=ProtectKernelTunables=yes
--property=LockPersonality=yes
--property=MemoryDenyWriteExecute=yes
--property=NoNewPrivileges=yes
--property=PrivateDevices=yes
--property=PrivateTmp=yes
--property=ProtectClock=yes
--property=ProtectControlGroups=yes
--property=ProtectHome=yes
--property=ProtectHostname=yes
--property=ProtectKernelLogs=yes
--property=ProtectKernelModules=yes
--property=ProtectProc=invisible
--property=ProtectSystem=strict
--property=RestrictAddressFamilies=AF_UNIX AF_NETLINK AF_INET AF_INET6 AF_PACKET
--property=RestrictNamespaces=yes
--property=RestrictRealtime=yes
--property=RestrictSUIDSGID=yes
--property=SystemCallArchitectures=native
--property=SystemCallErrorNumber=EPERM
--property=SystemCallFilter=@system-service
/usr/lib/systemd/systemd-networkd`, "\n")
	got := networkdArgs("spawnah-lab-web")
	if !slices.Equal(got, want) {
		t.Errorf("args:\n%s\nnot:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Two of one user could signal each other.
	if got[6] == networkdArgs("spawnah-lab-db")[6] {
		t.Errorf("two containers' run as %s", got[6])
	}
}

// Nothing is asked of a bridge whose spanning tree still holds the port back.
func TestWaitForwarding(t *testing.T) {
	newFakeNetworkd(t)
	port := filepath.Join(sysNet, "vt-1", "brport")
	must(t, os.MkdirAll(port, 0o755))
	set := func(state string) {
		must(t, os.WriteFile(filepath.Join(port, "new"), []byte(state+"\n"), 0o600))
		must(t, os.Rename(filepath.Join(port, "new"), filepath.Join(port, "state")))
	}
	var log []string
	logf := func(format string, a ...any) { log = append(log, fmt.Sprintf(format, a...)) }
	wait := func(limit time.Duration, tap string) error {
		log = nil
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		return waitForwarding(ctx, Link{Kind: KindBridge, Tap: tap, Bridge: "br1"}, "eth0", logf)
	}
	set("3")
	if err := wait(time.Minute, "vt-1"); err != nil || len(log) != 0 {
		t.Errorf("no spanning tree: %v, log %q", err, log)
	}
	if err := wait(time.Minute, "vt-2"); err != nil {
		t.Errorf("a port nothing is known of: %v", err)
	}
	set("1")
	if err := wait(200*time.Millisecond, "vt-1"); err == nil || !strings.HasPrefix(err.Error(), "eth0: br1 has passed nothing from it for ") {
		t.Errorf("still held back: %v", err)
	}
	began := time.Now()
	// One after the other: two timers of their own overlap on a busy machine.
	time.AfterFunc(200*time.Millisecond, func() {
		set("2")
		time.AfterFunc(200*time.Millisecond, func() { set("3") })
	})
	err := wait(time.Minute, "vt-1")
	if took := time.Since(began); took < 400*time.Millisecond {
		t.Errorf("waited only %s", took)
	}
	if err != nil || len(log) != 1 || log[0] != "eth0: waiting for the spanning tree of br1 to let it through" {
		t.Errorf("let through: %v, log %q", err, log)
	}
}

func TestDHCP(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	const name = "spawnah-lab-web"
	f := newFakeNetworkd(t)
	addLinkUp(t, &netlink.Bridge{LinkAttrs: attrs("br0", nil)})
	var log []string
	logf := func(format string, a ...any) { log = append(log, fmt.Sprintf(format, a...)) }
	start := func(ctx context.Context, links ...string) error {
		t.Helper()
		var ls []Link
		for _, s := range links {
			l, err := ParseLink(s)
			must(t, err)
			ls = append(ls, l)
		}
		f.calls, log = nil, nil
		must(t, StopDHCP(ctx, f.run, name))
		must(t, Up(ctx, name, ls, t.Logf))
		return StartDHCP(ctx, f.run, "/usr/local/bin/spawnah", name, ls, logf)
	}
	const dhcp = "kind=bridge,tap=vt-1,bridge=br0,mac=02:00:00:00:00:01,address=dhcp"
	fixed := func(address string) string {
		return "kind=bridge,tap=vt-2,bridge=br0,mac=02:00:00:00:00:02,address=" + address
	}

	// Nothing is run for a container with a fixed address.
	must(t, start(t.Context(), fixed("10.1.0.2/24")))
	if len(f.calls) != 0 {
		t.Errorf("ran %q", f.calls)
	}

	port := filepath.Join(sysNet, "vt-1", "brport")
	must(t, os.MkdirAll(port, 0o755))
	must(t, os.WriteFile(filepath.Join(port, "state"), []byte("1\n"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	err := start(ctx, dhcp)
	cancel()
	if err == nil || !strings.HasPrefix(err.Error(), "eth0: br0 has passed nothing from it for ") || len(f.calls) != 0 {
		t.Errorf("held back by the bridge: %v, ran %q", err, f.calls)
	}
	must(t, os.RemoveAll(port))

	f.listen(t, name)
	f.set(noLease)
	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	err = start(ctx, dhcp)
	cancel()
	if err == nil || !strings.HasPrefix(err.Error(), "eth0: no DHCP server on br0 gave it an address in ") {
		t.Errorf("no server: %v", err)
	}

	time.AfterFunc(200*time.Millisecond, func() { f.set(halfway) })
	time.AfterFunc(400*time.Millisecond, func() { f.set(leased) })
	must(t, start(t.Context(), dhcp, fixed("10.1.0.2/24,gateway=10.1.0.1")))
	if len(f.calls) != 3 || f.calls[0] != "systemctl stop spawnah-dhcp*@lab-web.*" ||
		!strings.HasPrefix(f.calls[1], "systemd-run --unit=spawnah-dhcp@lab-web.service ") || !strings.HasSuffix(f.calls[1], " "+Networkd) ||
		!strings.Contains(f.calls[1], " --property=NetworkNamespacePath=/run/netns/spawnah-lab-web ") ||
		!strings.Contains(f.calls[2], " --path-property=DefaultDependencies=no ") ||
		!strings.Contains(f.calls[2], " --path-property=PathChanged="+stateDir+"/lab-web/links/2 ") ||
		!strings.HasSuffix(f.calls[2], " /usr/local/bin/spawnah internal ct-dns --netns spawnah-lab-web --interface eth0") {
		t.Errorf("ran %q", f.calls)
	}
	if len(log) != 2 || log[0] != "eth0: 192.168.20.7/24 by DHCP, bridge on br0" {
		t.Errorf("log %q", log)
	}
	path := ResolvConf(name)
	before, err := os.Stat(path)
	must(t, err)
	for _, step := range []struct{ what, answer, want string }{
		{"the lease's", leased, "nameserver 192.168.20.1\nnameserver 1.1.1.1\n"},
		{"changed", strings.Replace(leased, "1.1.1.1", "8.8.8.8", 1), "nameserver 192.168.20.1\nnameserver 8.8.8.8\n"},
		{"no lease now", noLease, "nameserver 192.168.20.1\nnameserver 8.8.8.8\n"},
		{"none in it", halfway, "nameserver 10.0.0.53\n"},
	} {
		f.set(step.answer)
		must(t, UpdateDNS(t.Context(), name, "eth0", t.Logf))
		if got, err := os.ReadFile(path); err != nil || string(got) != step.want {
			t.Errorf("%s: %q, %v", step.what, got, err)
		}
	}
	// The container has the file mounted, not its name.
	if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
		t.Errorf("another file: %v", err)
	}

	f.set(leased)
	if err := start(t.Context(), dhcp, fixed("192.168.20.9/28")); err == nil || !strings.Contains(err.Error(), "overlaps the network eth1 is on (192.168.20.0/28)") {
		t.Errorf("clash: %v", err)
	}
	f.set(halfway)
	time.AfterFunc(200*time.Millisecond, func() { f.set(strings.Replace(halfway, "configuring", "configured", 1)) })
	must(t, start(t.Context(), dhcp))
	if got, err := os.ReadFile(path); err != nil || len(got) != 0 {
		t.Errorf("servers with no way to them: %q, %v", got, err)
	}

	f.calls = nil
	must(t, StopDHCP(t.Context(), f.run, name))
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) || len(f.calls) != 1 {
		t.Errorf("after the stop: %v, ran %q", err, f.calls)
	}
}
