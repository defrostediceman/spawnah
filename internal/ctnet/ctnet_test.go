// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package ctnet

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

func TestParseLink(t *testing.T) {
	for _, s := range []string{
		"kind=network,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01",
		"kind=network,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01,ip=10.0.0.5",
		"kind=switch,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01",
		"kind=bridge,tap=vt-2,bridge=br0,mac=02:00:00:00:00:02,address=192.168.1.5/24,gateway=192.168.1.1",
		"kind=macvlan,parent=eno1,mac=02:00:00:00:00:03,address=192.168.1.6/24",
		"kind=ipvlan,parent=eno1,address=192.168.1.7/24",
		"kind=interface,parent=enp5s0,address=10.1.0.2/16,gateway=10.1.0.1",
		"kind=macvlan,parent=eno1.20,mac=02:00:00:00:00:03,address=dhcp",
		"kind=interface,parent=enp5s0,address=dhcp",
	} {
		l, err := ParseLink(s)
		if err != nil || l.String() != s {
			t.Errorf("%q: %+v, %v", s, l, err)
		}
	}
	for _, s := range []string{
		"",
		"kind=network,tap=vt-1,bridge=sp-1",
		"kind=network,tap=vt-1,bridge=sp-1,mac=nomac",
		"kind=network,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01,ip=x",
		"kind=bridge,tap=vt-2,bridge=br0,mac=02:00:00:00:00:02",
		"kind=switch,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01,ip=10.0.0.5",
		"kind=ipvlan,parent=eno1",
		"kind=ipvlan,parent=eno1,address=dhcp,gateway=10.0.0.1",
		"kind=tunnel,parent=eno1,address=10.0.0.1/24",
		"kind=ipvlan,parent=eno1,address=10.0.0.1/24,colour=red",
	} {
		if _, err := ParseLink(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
	if (Link{Kind: KindInterface, Parent: "enp5s0"}).Name(3) != "enp5s0" || (Link{Kind: KindMacvlan}).Name(3) != "eth3" {
		t.Error("names")
	}
}

func TestHostNICHeld(t *testing.T) {
	if why := HostNICHeld("spawnah-no-such-nic"); why != "" {
		t.Errorf("a missing NIC is held: %q", why)
	}
	// lo is never a bridge port and never the default route.
	if why := HostNICHeld("lo"); why != "" {
		t.Errorf("lo: %q", why)
	}
}

// inNamespaces runs the test again as root of namespaces of its own, which has
// no host to touch, and reports whether this is that run. The process is PID 1
// there, whose network a NIC is given back to.
func inNamespaces(t *testing.T) bool {
	t.Helper()
	const marker = "SPAWNAH_TEST_NAMESPACES"
	if os.Getenv(marker) == "1" {
		// PID 1 is this process's first thread, so its other ones are to stay
		// in the network it is in.
		runtime.LockOSThread()
		t.Cleanup(runtime.UnlockOSThread)
		for fs, dir := range map[string]string{"tmpfs": "/run", "proc": "/proc"} {
			if err := unix.Mount(fs, dir, fs, 0, ""); err != nil {
				t.Skipf("no %s of its own here: %v", dir, err)
			}
		}
		// Its one user cannot open ping to all groups, as Up does.
		must(t, os.MkdirAll("/run/net/ipv4", 0o755))
		must(t, unix.Mount("/run/net", "/proc/sys/net", "", unix.MS_BIND, ""))
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v") //nolint:gosec // this test itself
	cmd.Env = append(os.Environ(), marker+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWNS | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	if _, ran := err.(*exec.ExitError); err != nil && !ran {
		t.Skipf("no namespaces of its own here: %v", err)
	}
	t.Logf("%s", out)
	if strings.Contains(string(out), "--- SKIP") {
		t.Skip("not in this kind of container")
	}
	if err != nil {
		t.Fatal(err)
	}
	return false
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// addLinkUp makes a link in the network the test is in.
func addLinkUp(t *testing.T, link netlink.Link) netlink.Link {
	t.Helper()
	err := netlink.LinkAdd(link)
	if errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("the kernel has no %s", link.Type())
	}
	must(t, err)
	made, err := netlink.LinkByName(link.Attrs().Name)
	must(t, err)
	must(t, netlink.LinkSetUp(made))
	return made
}

func attrs(name string, parent netlink.Link) netlink.LinkAttrs {
	a := netlink.NewLinkAttrs()
	a.Name = name
	if parent != nil {
		a.ParentIndex = parent.Attrs().Index
	}
	return a
}

// A container is put on one VLAN of the host's by each kind of link: it
// reaches a machine there, nothing on the NIC's own network, and leaves the
// host's VLAN interface as it was, given back if it was taken.
func TestContainerOnAVLAN(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	const name = "spawnah-lab-web"
	host, err := netns.Get()
	must(t, err)
	other, err := netns.New() // a machine at the other end of the NIC's cable
	must(t, err)
	listen := func(addr string) {
		ln, err := net.Listen("tcp4", addr)
		must(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, c.RemoteAddr().(*net.TCPAddr).IP.String())
				_ = c.Close()
			}
		}()
	}
	must(t, netns.Set(host))
	nic := addLinkUp(t, &netlink.Veth{LinkAttrs: attrs("enp1s0", nil), PeerName: "far", PeerNamespace: netlink.NsFd(other)})
	vlan := func(parent netlink.Link) netlink.Link {
		return addLinkUp(t, &netlink.Vlan{LinkAttrs: attrs(parent.Attrs().Name+".20", parent), VlanId: 20, VlanProtocol: netlink.VLAN_PROTOCOL_8021Q})
	}
	tagged := vlan(nic)

	must(t, netns.Set(other))
	far, err := netlink.LinkByName("far")
	must(t, err)
	must(t, netlink.LinkSetUp(far))
	for link, addr := range map[netlink.Link]string{far: "192.168.1.1/24", vlan(far): "192.168.20.1/24"} {
		a, err := netlink.ParseAddr(addr)
		must(t, err)
		must(t, netlink.AddrAdd(link, a))
	}
	listen("192.168.1.1:80")
	listen("192.168.20.1:80")
	must(t, netns.Set(host))

	from := func(addr string) string {
		ns, err := netns.GetFromPath(Path(name))
		must(t, err)
		defer ns.Close()
		must(t, netns.Set(ns))
		defer func() { must(t, netns.Set(host)) }()
		c, err := net.DialTimeout("tcp4", addr, 5*time.Second)
		if err != nil {
			return err.Error()
		}
		defer c.Close()
		got, _ := io.ReadAll(c)
		return string(got)
	}
	for _, link := range []string{
		"kind=macvlan,parent=enp1s0.20,mac=02:00:00:00:00:03,address=192.168.20.5/24",
		"kind=ipvlan,parent=enp1s0.20,address=192.168.20.5/24",
		"kind=interface,parent=enp1s0.20,address=192.168.20.5/24",
		"kind=bridge,tap=vt-1,bridge=br20,mac=02:00:00:00:00:04,address=192.168.20.5/24",
	} {
		l, err := ParseLink(link)
		must(t, err)
		if l.Kind == KindBridge {
			br := addLinkUp(t, &netlink.Bridge{LinkAttrs: attrs("br20", nil)})
			must(t, netlink.LinkSetMaster(tagged, br))
		}
		up := func() {
			t.Helper()
			err := Up(t.Context(), name, []Link{l}, t.Logf)
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skipf("the kernel has no %s", l.Kind)
			}
			must(t, err)
		}
		up()
		for range 20 { // again at once, as a restart is
			must(t, Down(name, []Link{l}))
			if l.Kind == KindInterface {
				back, err := netlink.LinkByName("enp1s0.20")
				must(t, err)
				must(t, netlink.LinkSetUp(back))
			}
			up()
		}
		if got := from("192.168.20.1:80"); got != "192.168.20.5" {
			t.Errorf("%s: the machine on the VLAN is asked by %q", l.Kind, got)
		}
		if got := from("192.168.1.1:80"); !strings.Contains(got, "unreachable") {
			t.Errorf("%s: the NIC's own network answers: %q", l.Kind, got)
		}
		_, err = netlink.LinkByName("enp1s0.20")
		if taken := err != nil; taken != (l.Kind == KindInterface) {
			t.Errorf("%s: the host has no VLAN interface now: %v", l.Kind, taken)
		}

		must(t, Down(name, []Link{l}))
		if _, err := os.Stat(Path(name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the namespace is still there: %v", l.Kind, err)
		}
		tagged, err = netlink.LinkByName("enp1s0.20")
		if err != nil {
			t.Fatalf("%s: the host's VLAN interface did not stay or come back: %v", l.Kind, err)
		}
		addrs, err := netlink.AddrList(tagged, netlink.FAMILY_V4)
		must(t, err)
		isUp := tagged.Attrs().Flags&net.FlagUp != 0
		if len(addrs) != 0 || isUp == (l.Kind == KindInterface) {
			t.Errorf("%s: the host's VLAN interface is up: %v, with addresses %v", l.Kind, isUp, addrs)
		}
		must(t, netlink.LinkSetUp(tagged))
	}
}
