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
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/defrostediceman/spawnah/internal/apply"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/defrostediceman/spawnah/internal/vmctl"
)

// cmdInternal runs the commands spawnah's own systemd units call.
func cmdInternal(e env, args []string) int {
	if !e.root {
		return e.fail(hint.New("spawnah internal must be run as root", "the units run it as root; it is not a command to run by hand"))
	}
	var name string
	var rest []string
	if len(args) > 0 {
		name, rest = args[0], args[1:]
	}
	if name == "" {
		fmt.Fprintln(e.stderr, "spawnah internal: missing command")
		return exitError
	}
	cmds := map[string]func(env, *flag.FlagSet, []string) error{
		"api":          internalAPI,
		"cred-run":     internalCredRun,
		"cred-wait":    internalCredWait,
		"ct-dns":       internalCtDNS,
		"ct-net-down":  internalCtNetDown,
		"ct-net-up":    internalCtNetUp,
		"ct-ready":     internalCtReady,
		"ct-run":       internalCtRun,
		"mounts-ready": internalMountsReady,
		"netd":         internalNetd,
		"net-down":     internalNetDown,
		"tap-attach":   internalTapAttach,
		"vm-poweroff":  internalVMPowerOff,
		"vm-run":       internalVMRun,
	}
	cmd, ok := cmds[name]
	if !ok {
		fmt.Fprintf(e.stderr, "spawnah internal: unknown command %q\n", name)
		return exitError
	}
	fs := flag.NewFlagSet("internal "+name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	err := cmd(e, fs, rest)
	var code exitCode
	if errors.As(err, &code) {
		return int(code)
	}
	if err != nil {
		fmt.Fprintf(e.stderr, "spawnah internal %s: %v\n", name, err)
		return exitError
	}
	return exitOK
}

// internalNetd is a network's service: it runs until systemd stops it.
func internalNetd(e env, fs *flag.FlagSet, args []string) error {
	bridge := fs.String("bridge", "", "bridge interface name")
	subnet := fs.String("subnet", "", "IPv4 subnet in CIDR form")
	mode := fs.String("mode", config.ModeNAT, "nat, routed, isolated or switch")
	leases := fs.String("leases", "", "DHCP lease file")
	apart := fs.Bool("isolate-guests", false, "keep the VMs on the network from reaching each other")
	block := fs.String("block", "", "what the guests may open no connection to, separated by commas, as the spec's block has it")
	noRoute := fs.Bool("no-default-route", false, "offer no router in DHCP")
	units := fs.String("units", "", "directory of the project's units, for reserved addresses")
	project := fs.String("project", "", "project the network belongs to")
	name := fs.String("network", "", "the network's name in its project")
	if err := fs.Parse(args); err != nil {
		return err
	}
	modes := map[string]network.Mode{config.ModeNAT: network.NAT, config.ModeRouted: network.Routed,
		config.ModeIsolated: network.Isolated, config.ModeSwitch: network.Switch}
	if _, ok := modes[*mode]; !ok {
		return fmt.Errorf("--mode %q: want %s, %s, %s or %s", *mode, config.ModeNAT, config.ModeRouted, config.ModeIsolated, config.ModeSwitch)
	}
	var prefix netip.Prefix
	if *mode != config.ModeSwitch {
		var err error
		if prefix, err = netip.ParsePrefix(*subnet); err != nil {
			return fmt.Errorf("--subnet: %w", err)
		}
	}

	var blocked network.Block
	if *block != "" {
		var err error
		if blocked.Host, blocked.Nets, err = config.ParseBlock(strings.Split(*block, ",")); err != nil {
			return fmt.Errorf("--block: %w", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if *project != "" {
		e.leaveAlone(ctx, *project)
	}
	return network.Run(ctx, network.Config{
		Bridge:    *bridge,
		Owner:     owner(*project, *name),
		Subnet:    prefix,
		Mode:      modes[*mode],
		LeaseFile: *leases,
		Reserved:  func() (map[string]netip.Addr, error) { return reservedAddresses(*units, *project, *name) },
		Guests:    func() ([]network.Guest, error) { return guests(*units, *project, *name) },

		IsolateGuests:  *apart,
		Block:          blocked,
		NoDefaultRoute: *noRoute,
		Logf:           func(format string, a ...any) { fmt.Fprintf(e.stderr, format+"\n", a...) },
	})
}

func guests(unitDir, project, name string) ([]network.Guest, error) {
	if unitDir == "" || project == "" {
		return nil, nil
	}
	existing, err := host.Discover(unitDir, project)
	if err != nil {
		return nil, err
	}
	var out []network.Guest
	// publish gives the guest whose cards were listed from first on its ports,
	// if they are published on this network.
	publish := func(first int, ports []string, on, ip string) {
		if on == name && first < len(out) {
			out[first].Forwards = forwards(ports, ip)
		}
	}
	for _, e := range existing {
		first := len(out)
		var ct resource.Container
		if e.Kind == resource.KindContainer && json.Unmarshal([]byte(e.Spec), &ct) == nil {
			for _, n := range ct.NICs {
				if n.Network == name && n.MAC != "" && n.Tap != "" {
					out = append(out, network.Guest{Port: n.Tap, MAC: n.MAC})
				}
			}
			on, ip := ct.PortNetwork()
			publish(first, ct.Ports, on, ip)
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
		on, ip := vm.PortNetwork()
		publish(first, vm.Ports, on, ip)
	}
	return out, nil
}

// forwards are a guest's ports as its network publishes them, less any that
// cannot be read: its unit was changed by hand.
func forwards(ports []string, ip string) []network.Forward {
	guest, err := netip.ParseAddr(ip)
	if err != nil || !guest.Is4() {
		return nil
	}
	var out []network.Forward
	for _, s := range ports {
		if p, err := config.ParsePort(s); err == nil {
			out = append(out, network.Forward{Host: p.Addr, HostPort: p.Host, UDP: p.UDP, Guest: guest, GuestPort: p.Guest})
		}
	}
	return out
}

// publishWait is how long a network has to publish a changed guest's ports:
// its daemon looks at the units every second.
const publishWait = 5 * time.Second

func awaitPublished(ctx context.Context, project, name string, ports map[string][]string) error {
	var want []network.Forward
	for _, ip := range slices.Sorted(maps.Keys(ports)) {
		want = append(want, forwards(ports[ip], ip)...)
	}
	ctx, cancel := context.WithTimeout(ctx, publishWait)
	defer cancel()
	missing, err := network.AwaitForwards(ctx, resource.BridgeName(project, name), want)
	if err != nil {
		return fmt.Errorf("whether its guests' ports are published could not be seen: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	unit := resource.UnitName(project, resource.KindNetwork, name)
	return hint.New(fmt.Sprintf("%d port(s) of its guests are not published, the first %s", len(missing), missing[0]),
		"see why with: journalctl -e -u %s; one started by an older spawnah takes ports up after: systemctl kill -s KILL %s, which leaves what is on it running", unit, unit)
}

// reservedAddresses returns the fixed addresses on a network, read from the
// installed units.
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
		if ip, err := netip.ParseAddr(vm.IP); err == nil && vm.Network == name && vm.MAC != "" {
			out[vm.MAC] = ip
		}
		for _, n := range vm.NICs {
			if ip, err := netip.ParseAddr(n.IP); err == nil && n.Network == name && n.MAC != "" {
				out[n.MAC] = ip
			}
		}
	}
	return out, nil
}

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

func internalCtNetUp(e env, fs *flag.FlagSet, args []string) error {
	timeout := fs.Duration("timeout", 30*time.Second, "how long to wait for the bridges and the networks' addresses")
	name, links, err := ctNetFlags(fs, args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	// A namespace's name is that of the container's machine: see vmOfSocket.
	if project, _, ok := strings.Cut(strings.TrimPrefix(name, "spawnah-"), "-"); ok {
		e.leaveAlone(ctx, project)
	}
	logf := func(format string, a ...any) { fmt.Fprintf(e.stdout, format+"\n", a...) }
	if err := ctnet.StopDHCP(ctx, ctnet.Runner(e.run), name); err != nil {
		return err
	}
	if err := ctnet.Up(ctx, name, links, logf); err != nil {
		return err
	}
	// This has a time limit of its own.
	return ctnet.StartDHCP(context.Background(), ctnet.Runner(e.run), e.bin, name, links, logf)
}

// internalCtDNS gives a container the DNS servers of its lease as it is now.
func internalCtDNS(e env, fs *flag.FlagSet, args []string) error {
	name := fs.String("netns", "", "network namespace name")
	ifname := fs.String("interface", "", "the container's interface with the lease")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || strings.ContainsAny(*name, "/.") || *ifname == "" {
		return errors.New("--netns, a plain name, and --interface are required")
	}
	err := ctnet.UpdateDNS(context.Background(), *name, *ifname, func(format string, a ...any) { fmt.Fprintf(e.stdout, format+"\n", a...) })
	// Its networkd has stopped, or is on its way back & notes the lease anew.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil
	}
	return err
}

// internalCtReady waits, after nspawn has said the container is up, for the
// container's init to be ready for the signal that stops it. Until init blocks
// its signals SIGRTMIN+3 is dropped, and a stop then leaves a stale mount.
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

// readySignals are blocked by nspawn's init once it is ready, and never waited
// for.
const readySignals = 1<<(syscall.SIGHUP-1) | 1<<(syscall.SIGUSR1-1) | 1<<(syscall.SIGTERM-1)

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

// execve is syscall.Exec; tests stand in for it.
var execve = syscall.Exec

// internalCtRun becomes the command it is given, systemd-nspawn, with each
// variable named read from the unit's credentials into its environment. It is
// not its parent: the unit's main process, which says when it is ready and is
// signalled at a stop, is nspawn as in any other container's.
func internalCtRun(_ env, fs *flag.FlagSet, args []string) error {
	var names []string
	fs.Func("env", "a variable to set from the credential of its name; repeated", func(name string) error {
		if !config.ValidEnv(name, "") {
			return errors.New("not a variable's name")
		}
		names = append(names, name)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if fs.NArg() == 0 || dir == "" {
		return errors.New("a command and $CREDENTIALS_DIRECTORY are required")
	}
	for _, name := range names {
		content, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // systemd's directory, and a variable's name
		if err != nil {
			return fmt.Errorf("env_files.%s: %w", name, err)
		}
		value, err := resource.EnvValue(name, content)
		if err != nil {
			return fmt.Errorf("env_files.%s: %w", name, err)
		}
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("env_files.%s: %w", name, err)
		}
	}
	// Go catches SIGPIPE, which systemd starts a service ignoring: ignored
	// again, so that nspawn starts as it does without this.
	signal.Ignore(syscall.SIGPIPE)
	if err := execve(fs.Arg(0), fs.Args(), os.Environ()); err != nil { //nolint:gosec // the unit's own command
		return fmt.Errorf("%s: %w", fs.Arg(0), err)
	}
	return nil
}

func internalCtNetDown(e env, fs *flag.FlagSet, args []string) error {
	name, links, err := ctNetFlags(fs, args)
	if err != nil {
		return err
	}
	// Whatever the unit says of the container now: up may have changed it while
	// the container ran.
	return errors.Join(ctnet.StopDHCP(context.Background(), ctnet.Runner(e.run), name), ctnet.Down(name, links))
}

func internalNetDown(_ env, fs *flag.FlagSet, args []string) error {
	bridge := fs.String("bridge", "", "bridge interface name")
	owner := fs.String("owner", "", "leave the bridge alone if it is labelled another's, as spawnah:PROJECT/NETWORK")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *bridge == "" {
		return fmt.Errorf("--bridge is required")
	}
	return network.Down(*bridge, *owner)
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
	// See trouble.go.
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
	vm := vmctl.VM{Machine: *machine, RuntimeDirs: []string{vmctl.RuntimeDir}, Alive: mainAlive}
	if *runtime != "" {
		vm.RuntimeDirs = append(vm.RuntimeDirs, *runtime)
	}
	// systemd runs this both to stop a VM and after one has stopped by
	// itself.
	if *mark != "" {
		if mainAlive() {
			_ = os.WriteFile(*mark, nil, 0o600) //nolint:gosec // the unit names the path
		}
		for _, dir := range vm.RuntimeDirs {
			if _, err := os.Stat(vmctl.SocketPath(dir, *machine)); err == nil { //nolint:gosec // the unit names the machine
				_ = os.WriteFile(*mark, nil, 0o600) //nolint:gosec // the unit names the path
				break
			}
		}
	}
	return vmctl.PowerOff(ctx, vm)
}

// mainAlive reports whether the main process of the service that systemd is
// stopping, and runs this for, is still there. systemd names none to an
// ExecStop= that follows the end of one.
func mainAlive() bool {
	pid, err := strconv.Atoi(os.Getenv("MAINPID"))
	return err == nil && pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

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

const qemuExtra = "SYSTEMD_VMSPAWN_QEMU_EXTRA"

// addPanicDevice has vmspawn ask QEMU for the device a guest reports a kernel
// panic to, after whatever the unit asks for. It is not in the unit, so that
// a VM gets it at its next start and no unit changes. A QEMU asked for a
// device it lacks, or for this one twice, ends at once, so it is asked first
// what it has: that starts no machine.
func addPanicDevice(ctx context.Context, run image.Runner) error {
	extra := os.Getenv(qemuExtra)
	if runtime.GOARCH != "amd64" || strings.Contains(extra, "pvpanic") {
		return nil
	}
	qemu, err := vmspawnQEMU()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// It exits 0 for a device it lacks too, and lists nothing.
	out, err := run(ctx, qemu, "-device", "pvpanic,help")
	if err != nil {
		return fmt.Errorf("asking %s for its pvpanic device: %w", qemu, err)
	}
	if !strings.Contains(string(out), "pvpanic") {
		return fmt.Errorf("%s has no pvpanic device", qemu)
	}
	return os.Setenv(qemuExtra, strings.TrimSpace(extra+" "+unit.PanicDevice))
}

// vmspawnQEMU is the QEMU systemd-vmspawn runs on x86, looked for as it does.
func vmspawnQEMU() (string, error) {
	for _, name := range []string{"qemu", "qemu-kvm", "/usr/libexec/qemu-kvm", "qemu-system-x86_64"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("no QEMU binary found")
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
	// A replace cut short left the VM's old disk put by: it is the VM's, put
	// back before the VM runs on what the replace had made of it.
	if project, name, ok := vmOfSocket(*socket); ok {
		if back, err := apply.RestoreReplaced(e.dataRoot, project, name); err != nil {
			return fmt.Errorf("putting back the VM's old disk, which a replace cut short put by: %w", err)
		} else if back {
			fmt.Fprintln(e.stderr, "spawnah: a replace was cut short: the VM's old disk, TPM state and firmware variables were put back")
		}
	}
	// RuntimeDirectory= is for the console socket: vmspawn gets the variable only
	// when the unit names one, or vm-poweroff could not find its control socket.
	if err := os.Unsetenv("RUNTIME_DIRECTORY"); err != nil {
		return err
	}
	if *runtime != "" {
		// The directory is emptied, so it has to be one spawnah made for the
		// purpose and nothing a mistaken unit could name.
		if !strings.HasPrefix(*runtime, resource.DataDir+"/") || filepath.Base(*runtime) != "run" || filepath.Clean(*runtime) != *runtime {
			return fmt.Errorf("--runtime %s: not a VM's run directory under %s", *runtime, resource.DataDir)
		}
		dir := e.dataRoot + *runtime
		err := os.RemoveAll(dir) //nolint:gosec // checked above
		if err == nil {
			err = os.MkdirAll(dir, 0o700) //nolint:gosec // checked above
		}
		if err != nil {
			if *state != "" {
				noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), err.Error()) })
			}
			return err
		}
		// vmspawn makes its throwaway layer under $RUNTIME_DIRECTORY.
		if err := os.Setenv("RUNTIME_DIRECTORY", dir); err != nil {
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
		if err := writeTmpfiles(*tmpfiles, files); err != nil {
			if *state != "" {
				noteTrouble(e, *state, func(t *trouble) { t.went(time.Now(), err.Error()) })
			}
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// Only an ephemeral VM's unit gives --runtime.
	if *runtime != "" {
		if err := addPanicDevice(ctx, e.run); err != nil {
			fmt.Fprintf(e.stderr, "spawnah: the VM will go on running if its guest's kernel panics: %v\n", err)
		}
	}
	logf := func(format string, a ...any) { fmt.Fprintf(e.stderr, format+"\n", a...) }
	if project, name, ok := vmOfSocket(*socket); ok {
		cards, err := vmCards(e.unitDir, project, name)
		if err != nil {
			logf("spawnah: the VM will not be put back on a bridge that it comes off: %v", err)
		}
		if len(cards) > 0 {
			e.leaveAlone(ctx, project)
			watch, done := context.WithCancel(ctx)
			defer done()
			go e.keepOnBridges(watch, cards, 2*time.Second, func(format string, a ...any) { logf("spawnah: "+format, a...) })
		}
	}
	s := &console.Server{
		Socket: *socket,
		Argv:   fs.Args(),
		Logf:   logf,
	}
	if *logConsole {
		lines := &console.Lines{Out: e.stderr, Prefix: "console: "}
		defer lines.Close()
		s.Log = lines
	}
	// vmspawn passes the guest's status reports on as systemd notifications.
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
	// See trouble.go.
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

// vmCards are the VM's cards, as its unit records them.
func vmCards(unitDir, project, name string) ([]network.Card, error) {
	existing, err := host.Discover(unitDir, project)
	if err != nil {
		return nil, err
	}
	for _, x := range existing {
		if x.Kind == resource.KindVM && x.Name == name {
			return bridgeCards(x), nil
		}
	}
	return nil, nil
}

const guestStatus = "STATUS=VM running: "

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
	if err := programOnlyRoot(fs.Arg(0)); err != nil {
		return fmt.Errorf("%s: %w", fs.Arg(0), err)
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

func runCredCommand(e env, argv []string, timeout time.Duration, extra []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the spec's own command, as its unit records it
	value := &capped{max: maxCredential + 1}              // room for the newline that is dropped
	cmd.Stdout = value
	cmd.Stderr = e.stderr
	cmd.Env = append(os.Environ(), extra...)
	// The time limit is for everything the command starts, a script's
	// children included, so they are one group and are stopped as one.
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
// a start: it waits, for as long as the VM's trouble has earned.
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
	// `spawnah up` removes the note to say: try now.
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(time.Second) {
		if _, err := os.Stat(*state); kept && errors.Is(err, os.ErrNotExist) { //nolint:gosec // the unit names the path
			break
		}
	}
	return nil
}

// vmOfSocket is the project and name of the VM whose console socket that is:
// its machine's name is PROJECT-NAME, and a project's name has no "-".
func vmOfSocket(socket string) (project, name string, ok bool) {
	machine := filepath.Base(filepath.Dir(socket))
	if socket != console.SocketPath(machine) {
		return "", "", false
	}
	project, name, ok = strings.Cut(machine, "-")
	return project, name, ok && project != "" && name != "" && resource.MachineName(project, name) == machine
}

func changeDisk(next string) error {
	dir := filepath.Dir(next)
	if filepath.Base(next) != "disk.next" || !strings.HasPrefix(dir, resource.DataDir+"/") {
		return fmt.Errorf("--next %s: not a VM's waiting disk under %s", next, resource.DataDir)
	}
	_, err := image.TakeNext(dir)
	return err
}

// owner is the label of a network's bridge; "" for a unit written before
// switch networks were told their names, which takes only a bridge with no
// label.
func owner(project, network string) string {
	if project == "" || network == "" {
		return ""
	}
	return resource.BridgeOwner(project, network)
}
