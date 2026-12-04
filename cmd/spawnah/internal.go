// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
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
	mode := fs.String("mode", config.ModeNAT, "nat or isolated")
	leases := fs.String("leases", "", "DHCP lease file")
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
	if *mode != config.ModeNAT && *mode != config.ModeIsolated {
		return fmt.Errorf("--mode %q: want %s or %s", *mode, config.ModeNAT, config.ModeIsolated)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return network.Run(ctx, network.Config{
		Bridge:    *bridge,
		Subnet:    prefix,
		NAT:       *mode == config.ModeNAT,
		LeaseFile: *leases,
		Reserved:  func() (map[string]netip.Addr, error) { return reservedAddresses(*units, *project, *name) },
		Logf:      func(format string, a ...any) { fmt.Fprintf(e.stderr, format+"\n", a...) },
	})
}

// reservedAddresses returns the fixed addresses of the VMs on a network, read
// from their units: what is installed is the record, as for everything else.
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

func internalTapAttach(_ env, fs *flag.FlagSet, args []string) error {
	tap := fs.String("tap", "", "tap interface name")
	bridge := fs.String("bridge", "", "bridge interface name")
	timeout := fs.Duration("timeout", 30*time.Second, "how long to wait for the tap")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tap == "" || *bridge == "" {
		return fmt.Errorf("--tap and --bridge are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	return network.AttachTap(ctx, *tap, *bridge)
}

func internalVMPowerOff(_ env, fs *flag.FlagSet, args []string) error {
	machine := fs.String("machine", "", "machine name")
	timeout := fs.Duration("timeout", 90*time.Second, "how long to wait for the guest to shut down")
	runtime := fs.String("runtime", "", "where an ephemeral VM's systemd-vmspawn keeps its machine directory")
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
	return vmctl.PowerOff(ctx, *machine, dirs...)
}

// exitCode carries a child's exit status out as spawnah's own.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

// internalVMRun is a VM's service: it runs systemd-vmspawn on a terminal of
// its own and serves that terminal for `spawnah console`.
func internalVMRun(e env, fs *flag.FlagSet, args []string) error {
	socket := fs.String("socket", "", "unix socket to serve the console on")
	runtime := fs.String("runtime", "", "where systemd-vmspawn makes its machine directory, instead of under /run")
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
		if err := os.RemoveAll(*runtime); err != nil { //nolint:gosec // checked above
			return err
		}
		if err := os.MkdirAll(*runtime, 0o700); err != nil { //nolint:gosec // checked above
			return err
		}
		if err := os.Setenv("RUNTIME_DIRECTORY", *runtime); err != nil {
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
	code, err := s.Run(ctx)
	if err != nil {
		return err
	}
	return exitCode(code)
}
