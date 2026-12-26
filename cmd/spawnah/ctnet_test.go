// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/ctnet"
)

// inNamespaces runs the test again as root of namespaces of its own, with a
// /run of its own, and reports whether this is that run.
func inNamespaces(t *testing.T) bool {
	t.Helper()
	const marker = "SPAWNAH_TEST_NAMESPACES"
	if os.Getenv(marker) == "1" {
		// PID 1 is this process's first thread: its other ones stay in the
		// network it is in.
		runtime.LockOSThread()
		t.Cleanup(runtime.UnlockOSThread)
		for fs, dir := range map[string]string{"tmpfs": "/run", "proc": "/proc"} {
			if err := unix.Mount(fs, dir, fs, 0, ""); err != nil {
				t.Skipf("no %s of its own here: %v", dir, err)
			}
		}
		// Its one user cannot open ping to all groups, as ct-net-up does.
		if err := errors.Join(os.MkdirAll("/run/net/ipv4", 0o755), unix.Mount("/run/net", "/proc/sys/net", "", unix.MS_BIND, "")); err != nil {
			t.Fatal(err)
		}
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

// What a container's unit runs starts its networkd, follows its lease's DNS
// servers and stops it all again.
func TestContainerNetByDHCP(t *testing.T) {
	if !inNamespaces(t) {
		return
	}
	f := newFixture(t)
	f.env.root = true
	var calls []string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+args[0]+" "+args[len(args)-1])
		return nil, nil
	}
	do := func(command string, args ...string) {
		t.Helper()
		calls = nil
		if code, out, _ := f.do(append([]string{"internal", command, "--netns", "spawnah-lab-web"}, args...)...); code != exitOK {
			t.Fatalf("%s: code %d\n%s", command, code, out)
		}
	}
	ran := func(want ...string) {
		t.Helper()
		if !slices.Equal(calls, want) {
			t.Errorf("ran %q, not %q", calls, want)
		}
	}
	servers := func(want string) {
		t.Helper()
		if got, err := os.ReadFile(ctnet.ResolvConf("spawnah-lab-web")); err != nil || string(got) != want {
			t.Errorf("DNS servers %q, %v, not %q", got, err, want)
		}
	}
	const (
		link  = "kind=bridge,tap=vt-1,bridge=br0,mac=02:00:00:00:00:01,address=dhcp"
		state = "/run/systemd/netif/spawnah/lab-web"
		stop  = "systemctl stop spawnah-dhcp*@lab-web.*"
	)
	if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "br0"}}); err != nil {
		t.Skipf("no bridge here: %v", err)
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(state, "io.systemd.Network"))
	if err != nil {
		t.Fatal(err)
	}
	// As with one that was killed.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	var dns atomic.Value
	dns.Store("192.168.20.1")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(c).ReadString(0)
			fmt.Fprintf(c, `{"parameters":{"Interface":{"Index":2,"AdministrativeState":"configured",`+
				`"Addresses":[{"AddressString":"192.168.20.7","PrefixLength":24,"ConfigSource":"DHCPv4"}],`+
				`"DNS":[{"AddressString":%q,"ConfigSource":"DHCPv4"}]}}}`+"\x00", dns.Load())
			_ = c.Close()
		}
	}()

	started := []string{"systemd-run --unit=spawnah-dhcp@lab-web.service " + ctnet.Networkd, "systemd-run --unit=spawnah-dhcp-dns@lab-web eth0"}
	do("ct-net-up", "--link", link)
	ran(started...)
	servers("nameserver 192.168.20.1\n")
	// What a start before it left behind is stopped first.
	do("ct-net-up", "--link", link)
	ran(append([]string{stop}, started...)...)

	dns.Store("192.168.20.2")
	do("ct-dns", "--interface", "eth0")
	servers("nameserver 192.168.20.2\n")
	// Its networkd was killed, and then has stopped.
	_ = ln.Close()
	do("ct-dns", "--interface", "eth0")
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}
	do("ct-dns", "--interface", "eth0")
	servers("nameserver 192.168.20.2\n")

	// The unit gives it no links, as it may be another's by now.
	do("ct-net-down")
	ran(stop)
	for _, path := range []string{filepath.Dir(ctnet.ResolvConf("spawnah-lab-web")), ctnet.Path("spawnah-lab-web")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", path, err)
		}
	}
	do("ct-net-down")
	ran()
}
