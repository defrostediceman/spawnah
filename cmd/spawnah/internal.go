// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/defrostediceman/spawnah/internal/vmctl"
)

// cmdInternal runs the commands spawnah's own systemd units call. They are
// not part of the user interface and may change between versions; units are
// re-rendered by `spawnah up`.
func cmdInternal(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "spawnah internal: missing command")
		return exitError
	}
	cmds := map[string]func(env, *flag.FlagSet, []string) error{
		"cred-run":    internalCredRun,
		"cred-wait":   internalCredWait,
		"ct-net-down": internalCtNetDown,
		"ct-net-up":   internalCtNetUp,
		"ct-ready":    internalCtReady,
		"netd":        internalNetd,
		"net-down":    internalNetDown,
		"tap-attach":  internalTapAttach,
		"vm-poweroff": internalVMPowerOff,
		"vm-run":      internalVMRun,
	}
	cmd, ok := cmds[args[0]]
	if !ok {
		fmt.Fprintf(e.stderr, "spawnah internal: unknown command %q\n", args[0])
		return exitError
	}
	fs := flag.NewFlagSet("internal "+args[0], flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	err := cmd(e, fs, args[1:])
	var code exitCode
	if errors.As(err, &code) {
		return int(code)
	}
	if err != nil {
		fmt.Fprintf(e.stderr, "spawnah internal %s: %v\n", args[0], err)
		return exitError
	}
	return exitOK
}

// internalNetd is a network's service: it runs until systemd stops it.
func internalNetd(e env, fs *flag.FlagSet, args []string) error {
	bridge := fs.String("bridge", "", "bridge interface name")
	subnet := fs.String("subnet", "", "IPv4 subnet in CIDR form")
	mode := fs.String("mode", config.ModeNAT, "nat, routed or isolated")
	leases := fs.String("leases", "", "DHCP lease file")
	apart := fs.Bool("isolate-guests", false, "keep the VMs on the network from reaching each other")
	units := fs.String("units", "", "directory of the project's units, for reserved addresses")
	project := fs.String("project", "", "project the network belongs to")
	name := fs.String("network", "", "the network's name in its project")
	if err := fs.Parse(args); err != nil {
		return err
	}
	prefix, err := netip.ParsePrefix(*subnet)
	if err != nil {
		return fmt.Errorf("--subnet: %w", err)
	}
	modes := map[string]network.Mode{config.ModeNAT: network.NAT, config.ModeRouted: network.Routed, config.ModeIsolated: network.Isolated}
	if _, ok := modes[*mode]; !ok {
		return fmt.Errorf("--mode %q: want %s, %s or %s", *mode, config.ModeNAT, config.ModeRouted, config.ModeIsolated)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return network.Run(ctx, network.Config{
		Bridge:    *bridge,
		Subnet:    prefix,
		Mode:      modes[*mode],
		LeaseFile: *leases,
		Reserved:  func() (map[string]netip.Addr, error) { return reservedAddresses(*units, *project, *name) },
		Guests:    func() ([]network.Guest, error) { return guests(*units, *project, *name) },

		IsolateGuests: *apart,
		Logf:          func(format string, a ...any) { fmt.Fprintf(e.stderr, format+"\n", a...) },
	})
}

// guests lists the VMs whose units put them on the network, with the port
// each one's tap is.
func guests(unitDir, project, name string) ([]network.Guest, error) {
	if unitDir == "" || project == "" {
		return nil, nil
	}
	existing, err := host.Discover(unitDir, project)
	if err != nil {
		return nil, err
	}
	var out []network.Guest
	for _, e := range existing {
		var ct resource.Container
		if e.Kind == resource.KindContainer && json.Unmarshal([]byte(e.Spec), &ct) == nil {
			for _, n := range ct.NICs {
				if n.Network == name && n.MAC != "" && n.Tap != "" {
					out = append(out, network.Guest{Port: n.Tap, MAC: n.MAC})
				}
			}
			continue
		}
		var vm resource.VM
		if e.Kind != resource.KindVM || json.Unmarshal([]byte(e.Spec), &vm) != nil {
			continue
		}
		if vm.Network == name && vm.MAC != "" {
			out = append(out, network.Guest{Port: unit.TapName(vm.Machine), MAC: vm.MAC})
		}
		for _, n := range vm.NICs {
			if n.Network == name && n.MAC != "" && n.Tap != "" {
				out = append(out, network.Guest{Port: n.Tap, MAC: n.MAC})
			}
		}
	}
	return out, nil
}

// reservedAddresses returns the fixed addresses of the VMs and containers on
// a network, read from their units: what is installed is the record, as for
// everything else.
func reservedAddresses(unitDir, project, name string) (map[string]netip.Addr, error) {
	out := map[string]netip.Addr{}
	if unitDir == "" || project == "" {
		return out, nil
	}
	existing, err := host.Discover(unitDir, project)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		var ct resource.Container
		if e.Kind == resource.KindContainer && json.Unmarshal([]byte(e.Spec), &ct) == nil {
			if ip, err := netip.ParseAddr(ct.IP); err == nil && len(ct.NICs) > 0 && ct.NICs[0].Network == name {
				out[ct.NICs[0].MAC] = ip
			}
			continue
		}
		var vm resource.VM
		if e.Kind != resource.KindVM || json.Unmarshal([]byte(e.Spec), &vm) != nil {
			continue
		}
		ip, err := netip.ParseAddr(vm.IP)
		if err != nil || vm.Network != name || vm.MAC == "" {
			continue
		}
		out[vm.MAC] = ip
	}
	return out, nil
}

// ctNetFlags reads the namespace and links of a container's network.
func ctNetFlags(fs *flag.FlagSet, args []string) (string, []ctnet.Link, error) {
	name := fs.String("netns", "", "network namespace name")
	var specs []string
	fs.Func("link", "an interface, as TAP,MAC,BRIDGE; repeated", func(s string) error {
		specs = append(specs, s)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}
	if *name == "" || strings.ContainsAny(*name, "/.") {
		return "", nil, fmt.Errorf("--netns: want a plain name")
	}
	var links []ctnet.Link
	for _, s := range specs {
		l, err := ctnet.ParseLink(s)
		if err != nil {
			return "", nil, err
		}
		links = append(links, l)
	}
	return *name, links, nil
}

// internalCtNetUp makes a container's network namespace before it starts.
func internalCtNetUp(e env, fs *flag.FlagSet, args []string) error {
	timeout := fs.Duration("timeout", 30*time.Second, "how long to wait for the bridges and addresses")
	name, links, err := ctNetFlags(fs, args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	return ctnet.Up(ctx, name, links, func(format string, a ...any) { fmt.Fprintf(e.stdout, format+"\n", a...) })
}

// internalCtReady waits, after nspawn has said the container is up, for the
// container's init to be ready for the signal that stops it. nspawn's small
// init blocks every signal in one go and waits for the ones it acts on, the
// one that stops it among them. Until then a signal it has no handler for is
// dropped by the kernel, as it is for any init: nspawn sends it the stop
// signal at a stop and waits; systemd gives up a minute later, and on Fedora
// aborts nspawn, which leaves behind a mount point that the next start
// refuses. A container stopped as soon as it is started, by a restart or a
// script, would get all of that.
//
// What it waits for is shown in its blocked signals, less the ones it is
// waiting for at the moment, which the kernel leaves out while it waits:
// so the sign is the signals it blocks and never waits for. It gives up as
// soon as nspawn, the unit's main process, is gone, as with a program that
// ends at once. Not being ready in time is left to the stop, as before: the
// container itself is running.
func internalCtReady(e env, fs *flag.FlagSet, args []string) error {
	project := fs.String("project", "", "project the container belongs to")
	name := fs.String("name", "", "the container's name")
	mainPID := fs.Int("main-pid", 0, "nspawn's process ID, the unit's main process")
	timeout := fs.Duration("timeout", 10*time.Second, "how long to wait")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *project == "" || *name == "" {
		return fmt.Errorf("--project and --name are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	leader := 0
	for {
		if *mainPID > 0 {
			if _, err := os.Stat(filepath.Join(e.proc, strconv.Itoa(*mainPID))); err != nil { //nolint:gosec // a number
				return nil // the container has ended: nothing to wait for
			}
		}
		// Asked once: machined is not asked again every few milliseconds.
		if leader == 0 {
			if n, err := e.containerLeader(ctx, *project, *name); err == nil {
				leader = n
			}
		}
		if leader > 0 {
			ready, gone := initReady(e.proc, leader)
			if ready || gone {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			fmt.Fprintf(e.stderr, "spawnah internal ct-ready: the container's init is not ready to be stopped after %s; a stop may take until its timeout\n", *timeout)
			return nil
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// readySignals are signals nspawn's init blocks with all the others and
// never waits for, so they show among its blocked signals once it has
// blocked them.
const readySignals = 1<<(syscall.SIGHUP-1) | 1<<(syscall.SIGUSR1-1) | 1<<(syscall.SIGTERM-1)

// initReady is whether process pid has blocked the signals an init that is
// ready blocks, and whether it is gone.
func initReady(proc string, pid int) (ready, gone bool) {
	status, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "status")) //nolint:gosec // a number
	if err != nil {
		return false, true
	}
	for _, line := range strings.Split(string(status), "\n") {
		if v, ok := strings.CutPrefix(line, "SigBlk:"); ok {
			mask, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			return err == nil && mask&readySignals == readySignals, false
		}
	}
	return false, false
}

// internalCtNetDown takes it away again once the container has stopped.
func internalCtNetDown(_ env, fs *flag.FlagSet, args []string) error {
	name, links, err := ctNetFlags(fs, args)
	if err != nil {
		return err
	}
	return ctnet.Down(name, links)
}

func internalNetDown(_ env, fs *flag.FlagSet, args []string) error {
	bridge := fs.String("bridge", "", "bridge interface name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *bridge == "" {
		return fmt.Errorf("--bridge is required")
	}
	return network.Down(*bridge)
}

func internalTapAttach(e env, fs *flag.FlagSet, args []string) error {
	tap := fs.String("tap", "", "tap interface name")
	bridge := fs.String("bridge", "", "bridge interface name")
	timeout := fs.Duration("timeout", 30*time.Second, "how long to wait for the tap")
	state := fs.String("trouble", "", "the VM's note of trouble, to add a failure to")
	done := fs.String("done", "", "file to make once the tap is attached")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tap == "" || *bridge == "" {
		return fmt.Errorf("--tap and --bridge are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	err := network.AttachTap(ctx, *tap, *bridge)
	// See trouble.go. A VM that cannot be attached is stopped by systemd and
	// started again, its commands with it; and vm-run does not take a VM
	// for settled until it has been.
	switch {
	case err != nil && *state != "":
		noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), "attaching the VM to its network: "+err.Error()) })
	case err == nil && *done != "":
		if werr := os.WriteFile(*done, nil, 0o600); werr != nil { //nolint:gosec // the unit names the path
			return werr
		}
	}
	return err
}

func internalVMPowerOff(_ env, fs *flag.FlagSet, args []string) error {
	machine := fs.String("machine", "", "machine name")
	timeout := fs.Duration("timeout", 90*time.Second, "how long to wait for the guest to shut down")
	runtime := fs.String("runtime", "", "where an ephemeral VM's systemd-vmspawn keeps its machine directory")
	mark := fs.String("mark", "", "file to make when a running VM is being stopped")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *machine == "" {
		return fmt.Errorf("--machine is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	// The VM being stopped may have been started by the unit as it was
	// before `ephemeral` changed, so both places are tried.
	dirs := []string{vmctl.RuntimeDir}
	if *runtime != "" {
		dirs = append(dirs, *runtime)
	}
	// systemd runs this both to stop a VM and after one has stopped by
	// itself. Only the first finds the VM there, and says so for vm-run,
	// which must not take a VM that was told to stop for one that died.
	if *mark != "" {
		for _, dir := range dirs {
			if _, err := os.Stat(vmctl.SocketPath(dir, *machine)); err == nil { //nolint:gosec // the unit names the machine
				_ = os.WriteFile(*mark, nil, 0o600) //nolint:gosec // the unit names the path
				break
			}
		}
	}
	return vmctl.PowerOff(ctx, *machine, dirs...)
}

// exitCode carries a child's exit status out as spawnah's own.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

// internalVMRun is a VM's service: it runs systemd-vmspawn on a terminal of
// its own and serves that terminal for `spawnah console`.
// writeTmpfiles writes the lines that write files in the guest to path,
// which only root may read, whole or not at all.
func writeTmpfiles(path string, files map[string]string) error {
	if filepath.Base(path) != unit.CredTmpfiles || filepath.Clean(path) != path || !strings.HasPrefix(path, resource.DataDir+"/") {
		return fmt.Errorf("--tmpfiles %s: not a VM's credential file under %s", path, resource.DataDir)
	}
	lines, err := unit.TmpfilesLines(files)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmpfiles-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(lines); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path) //nolint:gosec // checked above to be a VM's, under spawnah's own directory
}

func internalVMRun(e env, fs *flag.FlagSet, args []string) error {
	socket := fs.String("socket", "", "unix socket to serve the console on")
	logConsole := fs.Bool("log-console", false, "copy what the VM prints on its console to stderr, a line at a time")
	state := fs.String("trouble", "", "the VM's note of trouble, for a VM with credential commands")
	next := fs.String("next", "", "a disk to change over to, if it is there, before the VM is started")
	await := fs.String("await", "", "file that tap-attach makes, without which the VM is not taken for settled")
	stopping := fs.String("stopping", "", "file that vm-poweroff makes when the VM is told to stop")
	runtime := fs.String("runtime", "", "where systemd-vmspawn makes its machine directory, instead of under /run")
	healthy := fs.String("healthy", "", "the status the guest reports when it is in working order; a start that ends without it is trouble")
	tmpfiles := fs.String("tmpfiles", "", "where to write the tmpfiles.extra credential that writes inject.files")
	files := map[string]string{}
	fs.Func("file", "GUEST=HOST: one of inject.files; may be given more than once", func(v string) error {
		guest, host, ok := strings.Cut(v, "=")
		if !ok || !strings.HasPrefix(guest, "/") || !filepath.IsAbs(host) {
			return fmt.Errorf("%q: want GUEST=HOST, both full paths", v)
		}
		files[guest] = host
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *socket == "" || fs.NArg() == 0 {
		return fmt.Errorf("--socket and a command are required")
	}
	// The unit's RuntimeDirectory= is for the console socket. vmspawn would
	// take $RUNTIME_DIRECTORY as the place for its own too and put its control socket there
	// instead of under /run/systemd/vmspawn, where vm-poweroff looks for it:
	// the VM would then be killed at stop instead of shut down. So vmspawn
	// gets the variable only when the unit names a directory for it, and
	// vm-poweroff is given the same one.
	if err := os.Unsetenv("RUNTIME_DIRECTORY"); err != nil {
		return err
	}
	if *runtime != "" {
		// The directory is emptied, so it has to be one spawnah made for the
		// purpose and nothing a mistaken unit could name.
		if !strings.HasPrefix(*runtime, resource.DataDir+"/") || filepath.Base(*runtime) != "run" || filepath.Clean(*runtime) != *runtime {
			return fmt.Errorf("--runtime %s: not a VM's run directory under %s", *runtime, resource.DataDir)
		}
		// What a vmspawn that was killed left here is of no use to this one.
		// A directory that cannot be made, on a full disk for instance, is
		// a VM that cannot start: trouble, like any other.
		err := os.RemoveAll(*runtime) //nolint:gosec // checked above
		if err == nil {
			err = os.MkdirAll(*runtime, 0o700) //nolint:gosec // checked above
		}
		if err != nil {
			if *state != "" {
				noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), err.Error()) })
			}
			return err
		}
		if err := os.Setenv("RUNTIME_DIRECTORY", *runtime); err != nil {
			return err
		}
	}
	if *next != "" {
		if err := changeDisk(*next); err != nil {
			if *state != "" {
				noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), err.Error()) })
			}
			return err
		}
	}
	if *tmpfiles != "" {
		// inject.files as they are now, as vmspawn reads a credential's file
		// at each start.
		if err := writeTmpfiles(*tmpfiles, files); err != nil {
			if *state != "" {
				noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), err.Error()) })
			}
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	s := &console.Server{
		Socket: *socket,
		Argv:   fs.Args(),
		Logf:   func(format string, a ...any) { fmt.Fprintf(e.stderr, format+"\n", a...) },
	}
	// A console that is kept goes to stderr, which for a unit is the
	// journal, a line at a time and marked as the guest's.
	if *logConsole {
		lines := &console.Lines{Out: e.stderr, Prefix: "console: "}
		defer lines.Close()
		s.Log = lines
	}
	// A guest that says when it is in working order is listened to: vmspawn
	// passes on what the guest reports to whatever started it, as systemd's
	// own notifications.
	var reported <-chan struct{}
	if *healthy != "" {
		heard, closeNotify, err := listenHealthy(e, filepath.Join(filepath.Dir(*socket), "notify"), *healthy)
		if err != nil {
			if *state != "" {
				noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), err.Error()) })
			}
			return err
		}
		defer closeNotify()
		reported = heard
	}
	// See trouble.go. A VM that stays up, attached to its network if it has
	// one, is out of trouble; one that stops before it could have run
	// anything, and was not told to, is in it. A VM whose guest reports
	// that it is in working order is held to that instead: out of trouble
	// when it has said so, and in it if it stops without having said so.
	started := time.Now()
	finished := make(chan struct{})
	watched := make(chan struct{})
	well := false
	go func() {
		defer close(watched)
		if *state == "" {
			return
		}
		if reported != nil {
			select {
			case <-finished:
				// A report that came as the VM stopped still counts.
				select {
				case <-reported:
				default:
					return
				}
			case <-reported:
			}
			well = true
			if t, ok := readTrouble(*state); ok && !t.Since.IsZero() {
				noteTrouble(e, *state, func(t *trouble) { t.over() })
			}
			return
		}
		select {
		case <-finished:
			return
		case <-time.After(settled):
		}
		for *await != "" {
			if _, err := os.Stat(*await); err == nil { //nolint:gosec // the unit names the path
				break
			}
			select {
			case <-finished:
				return
			case <-time.After(time.Second):
			}
		}
		if t, ok := readTrouble(*state); ok && !t.Since.IsZero() {
			noteTrouble(e, *state, func(t *trouble) { t.over() })
		}
	}()
	code, err := s.Run(ctx)
	// A guest that reports and powers off in one breath: what it said may
	// still be on its way through the socket.
	if reported != nil {
		select {
		case <-reported:
		case <-time.After(200 * time.Millisecond):
		}
	}
	// The watcher is done with the note before this looks at it.
	close(finished)
	<-watched
	told := ctx.Err() != nil
	if *stopping != "" {
		if _, serr := os.Stat(*stopping); serr == nil { //nolint:gosec // the unit names the path
			told = true
		}
	}
	lived := time.Since(started)
	switch {
	case *state == "" || told:
	case reported != nil && !well:
		noteTrouble(e, *state, func(t *trouble) {
			t.went(time.Now(), fmt.Sprintf("the VM stopped after %s without its guest having reported %q", lived.Round(time.Second), *healthy))
		})
	case reported == nil && lived < settled:
		noteTrouble(e, *state, func(t *trouble) {
			t.went(time.Now(), fmt.Sprintf("the VM stopped %s after it started", lived.Round(time.Second)))
		})
	}
	if err != nil {
		return err
	}
	return exitCode(code)
}

// guestStatus is what systemd-vmspawn puts before a status the guest
// reports, when it passes it on.
const guestStatus = "STATUS=VM running: "

// listenHealthy makes the socket at path the place systemd-vmspawn sends its
// notifications, and closes the channel it returns when the guest has
// reported the status want. What else arrives is not kept.
func listenHealthy(e env, path, want string) (<-chan struct{}, func(), error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) { //nolint:gosec // beside the socket the unit names
		return nil, nil, err
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return nil, nil, fmt.Errorf("listening for the guest's status: %w", err)
	}
	if err := os.Setenv("NOTIFY_SOCKET", path); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	heard := make(chan struct{})
	go func() {
		buf := make([]byte, 64<<10)
		for said := false; ; {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			for _, line := range strings.Split(string(buf[:n]), "\n") {
				if !said && line == guestStatus+want {
					said = true
					fmt.Fprintf(e.stderr, "spawnah: the guest reported %q\n", want)
					close(heard)
				}
			}
		}
	}()
	return heard, func() { _ = conn.Close() }, nil
}

// maxCredential is the most systemd takes for one credential.
const maxCredential = 1 << 20

// internalCredRun runs a command and keeps what it prints as a credential
// for the VM that is about to start. One newline at the end is dropped: a
// command that prints a token ends the line, and the token has none.
func internalCredRun(e env, fs *flag.FlagSet, args []string) error {
	out := fs.String("out", "", "file to write the credential to")
	timeout := fs.Duration("timeout", 30*time.Second, "how long the command may take")
	state := fs.String("state", "", "the VM's note of trouble, to add a failure to")
	name := fs.String("name", "", "the credential's name, for that note")
	var extra []string
	fs.Func("env", "NAME=VALUE to add to the command's environment; may be repeated", func(kv string) error {
		if !strings.Contains(kv, "=") {
			return fmt.Errorf("%q is not NAME=VALUE", kv)
		}
		extra = append(extra, kv)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || fs.NArg() == 0 {
		return fmt.Errorf("--out and a command are required")
	}

	token, err := runCredCommand(e, fs.Args(), *timeout, extra)
	if err != nil {
		// See trouble.go: the VM's next starts wait the longer for this.
		if *state != "" {
			noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), "credential "+*name+": "+err.Error()) })
		}
		return err
	}
	tmp := *out + ".tmp"
	if err := os.WriteFile(tmp, token, 0o600); err != nil { //nolint:gosec // the unit names the path
		return err
	}
	return os.Rename(tmp, *out) //nolint:gosec // the unit names the path
}

// runCredCommand runs a credential's command and returns what it printed,
// less one newline at the end.
func runCredCommand(e env, argv []string, timeout time.Duration, extra []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the spec's own command, as its unit records it
	value := &capped{max: maxCredential + 1}              // room for the newline that is dropped
	cmd.Stdout = value
	cmd.Stderr = e.stderr
	cmd.Env = append(os.Environ(), extra...)
	// The time limit is for everything the command starts, a script's
	// children included, so they are one group and are stopped as one. One
	// that keeps the output open after the command has gone is not waited
	// for long either.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	switch {
	case value.over:
		return nil, fmt.Errorf("%s: printed more than a credential holds (%d bytes)", argv[0], maxCredential)
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%s: took longer than %s", argv[0], timeout)
	case errors.Is(err, exec.ErrWaitDelay):
		return nil, fmt.Errorf("%s: left something running that holds its output open", argv[0])
	case err != nil:
		return nil, fmt.Errorf("%s: %w", argv[0], err)
	}
	token := bytes.TrimSuffix(value.buf.Bytes(), []byte("\n"))
	switch {
	case len(token) == 0:
		return nil, fmt.Errorf("%s: printed nothing", argv[0])
	case len(token) > maxCredential:
		return nil, fmt.Errorf("%s: printed more than a credential holds (%d bytes)", argv[0], maxCredential)
	}
	return token, nil
}

// capped keeps what is written to it up to max bytes and refuses the rest.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.max {
		c.over = true
		return 0, errors.New("too much output")
	}
	return c.buf.Write(p)
}

// internalCredWait is the first thing a VM with credential commands does at
// a start: it waits, for as long as the VM's trouble has earned. See
// trouble.go.
func internalCredWait(e env, fs *flag.FlagSet, args []string) error {
	state := fs.String("state", "", "the VM's note of trouble")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state == "" {
		return fmt.Errorf("--state is required")
	}
	var wait time.Duration
	t, kept := noteTrouble(e, *state, func(t *trouble) { wait = t.begin(time.Now()) })
	if !kept {
		wait = max(wait, blindWait)
	}
	if wait == 0 {
		return nil
	}
	if t.Since.IsZero() {
		fmt.Fprintf(e.stderr, "spawnah: waiting %s before starting, as nothing can be noted about the VM's starts\n", wait)
	} else {
		fmt.Fprintf(e.stderr, "spawnah: the VM has been in trouble since %s (%s); waiting %s before trying again\n",
			t.Since.Format(time.RFC3339), t.Error, wait)
	}
	// `spawnah up` removes the note to say: try now. So the wait is taken a
	// second at a time, looking for the note.
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(time.Second) {
		if _, err := os.Stat(*state); kept && errors.Is(err, os.ErrNotExist) { //nolint:gosec // the unit names the path
			break
		}
	}
	return nil
}

// changeDisk makes the disk waiting at next, if there is one, the VM's disk.
func changeDisk(next string) error {
	dir := filepath.Dir(next)
	if filepath.Base(next) != "disk.next" || !strings.HasPrefix(dir, resource.DataDir+"/") {
		return fmt.Errorf("--next %s: not a VM's waiting disk under %s", next, resource.DataDir)
	}
	_, err := image.TakeNext(dir)
	return err
}
