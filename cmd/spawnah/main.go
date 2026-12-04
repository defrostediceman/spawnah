// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Command spawnah makes a host's virtual machines and networks match a
// declarative TOML spec.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/defrostediceman/spawnah/internal/apply"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// Set by the build (see the justfile).
var (
	version = "dev"
	commit  = "unknown"
)

const defaultSpec = "spawnah.toml"

// Exit codes. plan uses exitChanges to say the host differs from the spec.
const (
	exitOK      = 0
	exitError   = 1
	exitChanges = 2
)

const usage = `Usage: spawnah <command> [flags]

Commands:
  plan      Show what would change to make this host match the spec
  up        Make this host match the spec
  down      Stop everything in the spec's project, keeping disks
  destroy   Remove everything in the spec's project, disks included
  status    Show the spec's resources, their state and addresses
  console   Attach this terminal to a VM's console: spawnah console [-f FILE] VM
  version   Print the version

Flags:
  -f FILE   Spec file (default "spawnah.toml")
  -y        up, destroy: do not ask before destroying data
`

// state is what spawnah needs to ask of systemd beyond changing it.
type state interface {
	apply.Systemd
	// State is the unit's ActiveState, e.g. "active", "inactive", "failed".
	State(ctx context.Context, unit string) string
}

type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	// unitDir is where spawnah's systemd units live.
	unitDir string
	systemd state
	run     image.Runner
	// bin is the path units use to call back into spawnah.
	bin  string
	root bool
}

func main() {
	bin, err := os.Executable()
	if err == nil {
		bin, err = filepath.EvalSymlinks(bin)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "spawnah: finding my own path: %v\n", err)
		os.Exit(exitError)
	}
	e := env{
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		unitDir: resource.UnitDir,
		systemd: systemctl{run: runCommand},
		run:     runCommand,
		bin:     bin,
		root:    os.Geteuid() == 0,
	}
	os.Exit(run(e, os.Args[1:]))
}

func run(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, usage)
		return exitError
	}
	switch args[0] {
	case "plan", "up", "down", "destroy", "status", "console":
		return cmdSpec(e, args[0], args[1:])
	case "internal":
		return cmdInternal(e, args[1:])
	case "version", "--version":
		fmt.Fprintf(e.stdout, "spawnah %s (%s)\n", version, commit)
		return exitOK
	case "help", "-h", "--help":
		fmt.Fprint(e.stdout, usage)
		return exitOK
	}
	fmt.Fprintf(e.stderr, "spawnah: unknown command %q\n\n%s", args[0], usage)
	return exitError
}

// cmdSpec runs the commands that work from a spec file.
func cmdSpec(e env, name string, args []string) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	yes := new(bool)
	if name == "up" || name == "destroy" {
		yes = fs.Bool("y", false, "do not ask before destroying data")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	if name == "console" {
		if fs.NArg() != 1 {
			fmt.Fprintln(e.stderr, "usage: spawnah console [-f FILE] VM")
			return exitError
		}
	} else if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "spawnah %s: unexpected argument %q\n", name, fs.Arg(0))
		return exitError
	}
	if name != "plan" && name != "status" && !e.root {
		fmt.Fprintf(e.stderr, "spawnah %s: must be run as root\n", name)
		return exitError
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(*file)
	if err != nil {
		fmt.Fprintf(e.stderr, "spawnah: %s: %v\n", *file, err)
		return exitError
	}
	if name == "console" {
		if err := cmdConsole(e, cfg, fs.Arg(0)); err != nil {
			fmt.Fprintf(e.stderr, "spawnah: %v\n", err)
			return exitError
		}
		return exitOK
	}
	code, err := map[string]func(context.Context, env, *config.Config, bool) (int, error){
		"plan": cmdPlan, "up": cmdUp, "down": cmdDown, "destroy": cmdDestroy, "status": cmdStatus,
	}[name](ctx, e, cfg, *yes)
	if err != nil {
		fmt.Fprintf(e.stderr, "spawnah: %v\n", err)
		return exitError
	}
	return code
}

// discover returns the project's resources on this host with their run state.
func discover(ctx context.Context, e env, project string) ([]host.Existing, error) {
	existing, err := host.Discover(e.unitDir, project)
	if err != nil {
		return nil, err
	}
	for i := range existing {
		existing[i].Active = e.systemd.State(ctx, existing[i].UnitName()) == "active"
	}
	return existing, nil
}

func (e env) applier() *apply.Applier {
	logf := func(format string, a ...any) { fmt.Fprintf(e.stdout, format+"\n", a...) }
	builder := &image.Builder{Run: e.run, CacheDir: filepath.Join(resource.DataDir, "images"), Logf: logf}
	return &apply.Applier{
		Systemd: e.systemd,
		Base:    builder.Base,
		NetDown: network.Down,
		Unit:    unit.Options{Bin: e.bin, UnitDir: e.unitDir},
		Logf:    logf,
	}
}

func cmdPlan(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	actions := plan.Diff(resource.FromConfig(cfg), existing)
	plan.Render(e.stdout, actions)
	if len(actions) > 0 {
		return exitChanges, nil
	}
	return exitOK, nil
}

func cmdUp(ctx context.Context, e env, cfg *config.Config, yes bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	actions := plan.Diff(resource.FromConfig(cfg), existing)
	plan.Render(e.stdout, actions)
	if len(actions) == 0 {
		return exitOK, nil
	}
	if !confirm(e, actions, yes) {
		return exitError, errors.New("not applied")
	}
	fmt.Fprintln(e.stdout)
	if err := e.applier().Apply(ctx, actions); err != nil {
		return exitError, err
	}
	fmt.Fprintln(e.stdout, "\nDone.")
	return exitOK, nil
}

func cmdDown(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	if err := e.applier().Down(ctx, existing); err != nil {
		return exitError, err
	}
	return exitOK, nil
}

func cmdDestroy(ctx context.Context, e env, cfg *config.Config, yes bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	actions := plan.DestroyAll(existing)
	plan.Render(e.stdout, actions)
	if len(actions) > 0 {
		if !confirm(e, actions, yes) {
			return exitError, errors.New("not destroyed")
		}
		fmt.Fprintln(e.stdout)
	}
	a := e.applier()
	if err := a.Apply(ctx, actions); err != nil {
		return exitError, err
	}
	return exitOK, a.CleanProject(cfg.Project)
}

// confirm asks before a plan that destroys data, unless -y was given.
func confirm(e env, actions []plan.Action, yes bool) bool {
	destructive := false
	for _, a := range actions {
		destructive = destructive || a.Destructive()
	}
	if !destructive || yes {
		return true
	}
	fmt.Fprint(e.stdout, "\nThis destroys data. Type \"yes\" to continue: ")
	line, _ := bufio.NewReader(e.stdin).ReadString('\n')
	return strings.TrimSpace(line) == "yes"
}

func cmdStatus(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RESOURCE\tSTATE\tADDRESS")
	for _, r := range resource.FromConfig(cfg) {
		st := "absent"
		if _, err := os.Stat(unit.Path(r.Project, r.Kind, r.Name, unit.Options{UnitDir: e.unitDir})); err == nil {
			st = e.systemd.State(ctx, r.UnitName())
		}
		addr := "-"
		switch {
		case r.Kind == resource.KindNetwork:
			addr = r.Network.Subnet.String()
		case st == "active" && r.VM.Network != "":
			if ip := vmAddress(r); ip != "" {
				addr = ip
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", r.ID(), st, addr)
	}
	return exitOK, w.Flush()
}

// cmdConsole attaches the terminal to a VM's console until it is detached.
func cmdConsole(e env, cfg *config.Config, vm string) error {
	if _, ok := cfg.VMs[vm]; !ok {
		return fmt.Errorf("no vm %q in the spec", vm)
	}
	in, ok := e.stdin.(*os.File)
	if !ok {
		return errors.New("console needs a terminal or a file as its input")
	}
	return console.Attach(console.SocketPath(resource.MachineName(cfg.Project, vm)), in, e.stdout)
}

// vmAddress is the address the VM's network leased to it, found by the MAC
// the bridge sees behind the VM's tap. Empty if it has none yet.
func vmAddress(r resource.Resource) string {
	macs, err := network.GuestMACs(unit.TapName(r.VM.Machine))
	if err != nil {
		return ""
	}
	leases, err := network.ReadLeases(resource.LeaseFile(r.Project, r.VM.Network))
	if err != nil {
		return ""
	}
	for _, l := range leases {
		for _, mac := range macs {
			if l.MAC == mac {
				return l.IP.String()
			}
		}
	}
	return ""
}
