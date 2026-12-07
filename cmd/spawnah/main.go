// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Command spawnah makes a host's virtual machines and networks match a
// declarative TOML spec.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/defrostediceman/spawnah/internal/apply"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/registry"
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
  refresh   Only put a new disk by for each ephemeral VM whose image has
            moved, for its next start: what a timer can run unattended
  down      Stop everything in the spec's project, keeping disks
  destroy   Remove everything in the spec's project, disks included
  start     Start the VMs and containers named: spawnah start NAME...
  stop      Stop the VMs and containers named, until they are started
            again, by start or by up: spawnah stop NAME...
  restart   Restart the VMs and containers named, or start them
  status    Show the spec's resources, their state and addresses
  ps        Show the VMs and containers that are up; with one's name,
            the processes running in it: spawnah ps [VM|CONTAINER]
  top       The processes running in a VM or container, as ps NAME
  cp        Copy a file or directory between the host and a running
            container: spawnah cp [-f FILE] SRC DEST, one of them NAME:PATH
  inspect   All spawnah knows of the VMs, containers or networks named, as
            JSON, or each through --format '{{.state}} {{.address}}':
            spawnah inspect [-f FILE] [--format TEMPLATE] NAME...
  stats     What the VMs and containers that are up, or those named, use
            of processor, memory and disk, refreshed until interrupted:
            spawnah stats [-f FILE] [--no-stream] [--json] [NAME...]
  exec      Run a command, or a shell, in a running VM or container:
            spawnah exec [-f FILE] [-u USER] [-it] NAME [COMMAND [ARG...]];
            with --console, attach this terminal to a VM's console, which
            --escape '^A' changes the key to detach from (default ^])
  logs      Show what a container's program, or a VM, has printed, from
            the journal: spawnah logs [--follow] [-n LINES] [--since TIME] NAME
  images    List the disks built from images and kept for making VMs;
            "spawnah images prune" removes those no VM was made from,
            "spawnah images rm DISK..." the ones named; podman's
            "image ls", "image rm", "rmi" and "image prune -a" do the same
  check     Check that this host has what spawnah needs
  version   Print the version

Flags:
  -f FILE   Spec file (default "spawnah.toml")
  --json    plan, status, ps, stats: print JSON, for a program to read
  --replace VM
            plan, up: build the VM's disk again from its image, losing
            what is on it; may be given more than once
  -l KEY=VALUE
            Only the VMs with this label, and the networks they are on;
            may be given more than once, and a VM needs all of them
  -y        up, destroy: do not ask before destroying data
  -v        Show the output of a command that failed
`

// state is what spawnah needs to ask of systemd beyond changing it.
type state interface {
	apply.Systemd
	// State is the unit's ActiveState, such as "active", "inactive" or "failed".
	State(ctx context.Context, unit string) string
	// Disabled is whether the unit has been kept from starting at boot.
	Disabled(ctx context.Context, unit string) bool
	// Health is how often systemd has restarted the unit since it was last
	// started by `up` or by hand (-1 if it does not say), and the
	// credential commands whose last run failed.
	Health(ctx context.Context, unit string) (restarts int, failed []credFailure)
}

type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	// json has plan and status print JSON.
	json bool
	// replace names the VMs whose disks plan and up build again.
	replace []string
	// selector, each key=value, limits a command to the VMs with all of
	// those labels.
	selector []string
	// unitDir is where spawnah's systemd units live.
	unitDir string
	// dataRoot is put before the paths of VMs' files; empty outside tests.
	dataRoot string
	// leaveStopped has a refresh leave stopped the VMs down or stop stopped.
	leaveStopped bool
	// cacheDir holds the base disks VMs' own are copied from.
	cacheDir string
	// lockDir is where a project is locked against two commands changing
	// it at once; empty for no locking.
	lockDir string
	// tmpDir is where a decrypted login file is kept for the length of a
	// command: in memory. authPlain is that file, when there is one.
	tmpDir    string
	authPlain string
	systemd   state
	run       image.Runner
	// bin is the path units use to call back into spawnah. checkBin, when
	// set, says whether units may safely be pointed at it.
	bin      string
	checkBin func(path string) error
	// digest, when set, asks the registry what an image's name stands for
	// now.
	digest func(ctx context.Context, image, authFile string) (string, error)
	root   bool
	// proc is where the processes are, /proc outside tests.
	proc string
	// cgroup is where the control groups are, /sys/fs/cgroup outside tests.
	cgroup string
	// interact runs a command for the one at this terminal, in the
	// environment given and connected as mode says, and returns its exit
	// status.
	interact func(args, environ []string, mode console.Mode) (int, error)
	// journal runs journalctl for logs: see runJournal.
	journal func(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error)
	// onConsole types a command at a VM's console: see console.RunOnConsole.
	onConsole func(ctx context.Context, socket, command string, out io.Writer) (int, error)
	// running has status show only the VMs and containers that are up: ps.
	running bool
	// statsEvery is how often stats refreshes, 2s if unset; statsRounds,
	// for tests, how many times before it ends.
	statsEvery  time.Duration
	statsRounds int
	// stdoutTerminal is whether standard output is a terminal, which
	// stats redraws in place.
	stdoutTerminal bool
	// verbose adds a failed command's own output to the error.
	verbose bool
}

// fail prints an error as one line for the cause and one for what to do
// about it. A failed command's own output is shown only when asked for.
func (e env) fail(err error) int {
	fmt.Fprintf(e.stderr, "spawnah: %v\n", err)
	h := hint.Of(err)
	var cmd *commandError
	if errors.As(err, &cmd) && cmd.output != "" {
		if e.verbose {
			for _, line := range strings.Split(cmd.output, "\n") {
				fmt.Fprintf(e.stderr, "  %s\n", line)
			}
		} else if h == "" {
			h = fmt.Sprintf("run again with -v to see what %s said", cmd.name)
		}
	}
	if h != "" {
		fmt.Fprintf(e.stderr, "hint: %s\n", h)
	}
	return exitError
}

func main() {
	bin, err := os.Executable()
	if err == nil {
		bin, err = filepath.EvalSymlinks(bin)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "spawnah: finding the spawnah binary: %v\n", err)
		os.Exit(exitError)
	}
	e := env{
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		unitDir:   resource.UnitDir,
		cacheDir:  filepath.Join(resource.DataDir, "images"),
		lockDir:   resource.DataDir,
		tmpDir:    "/run",
		systemd:   systemctl{run: runCommand},
		run:       runCommand,
		bin:       bin,
		checkBin:  rootOwned,
		digest:    lookUp,
		root:      os.Geteuid() == 0,
		proc:      "/proc",
		cgroup:    "/sys/fs/cgroup",
		interact:  interactive,
		onConsole: runOnConsole,
		journal:   runJournal,

		stdoutTerminal: isTerminal(os.Stdout),
	}
	os.Exit(run(e, os.Args[1:]))
}

func run(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, usage)
		return exitError
	}
	switch args[0] {
	case "plan", "up", "refresh", "down", "destroy", "status", "ps", "console", "exec", "logs", "start", "stop", "restart", "stats", "inspect", "cp":
		return cmdSpec(e, args[0], args[1:])
	case "check":
		return cmdCheck(e)
	case "images":
		return cmdImages(e, args[1:])
	case "image", "rmi":
		// podman's names for the same, for hands used to them.
		images, err := podmanImages(args)
		if err != nil {
			return e.fail(err)
		}
		return cmdImages(e, images)
	case "top":
		return cmdSpec(e, "top", args[1:])
	case "internal":
		return cmdInternal(e, args[1:])
	case "version", "--version":
		fmt.Fprintf(e.stdout, "spawnah %s (%s)\n", version, commit)
		return exitOK
	case "help", "-h", "--help":
		fmt.Fprint(e.stdout, usage)
		return exitOK
	}
	return e.fail(hint.New(fmt.Sprintf("unknown command %q", args[0]), "spawnah help lists the commands"))
}

// startStop is whether name is one of the commands that start or stop
// the VMs and containers named.
func startStop(name string) bool { return name == "start" || name == "stop" || name == "restart" }

// podmanImages turns podman's image commands, "image ls|list|rm|prune" and
// "rmi", into the arguments spawnah images takes. Nothing it does not know is
// passed on: a word after ls is not a command of its own, and a flag is not
// a name to remove.
func podmanImages(args []string) ([]string, error) {
	const names = "name them as spawnah image ls lists them, or by the start of the name"
	remove := func(cmd string, rest []string) ([]string, error) {
		if len(rest) == 0 {
			return nil, hint.New(cmd+" needs the disks or unpacked images to remove", names)
		}
		for _, a := range rest {
			if a == "-f" || a == "--force" {
				// podman's removes one that is in use, and what uses it.
				return nil, hint.New(cmd+" "+a+": spawnah never removes a disk or image in use", "drop %s; spawnah image ls shows what uses each", a)
			}
			if strings.HasPrefix(a, "-") {
				return nil, hint.New(fmt.Sprintf("%s: unexpected flag %q", cmd, a), names)
			}
		}
		return append([]string{"rm"}, rest...), nil
	}
	if args[0] == "rmi" {
		return remove("rmi", args[1:])
	}
	const commands = "spawnah image ls, spawnah image rm DISK..., or spawnah image prune -a"
	if len(args) == 1 {
		return nil, hint.New("image needs a command", commands)
	}
	switch sub, rest := args[1], args[2:]; sub {
	case "ls", "list":
		for _, a := range rest {
			// Every one is listed already.
			if a != "-a" && a != "--all" {
				return nil, hint.New(fmt.Sprintf("image %s: unexpected argument %q", sub, a), "spawnah image ls lists every cached disk and unpacked image; it takes nothing else")
			}
		}
		return nil, nil
	case "rm":
		return remove("image rm", rest)
	case "prune":
		// podman's plain prune removes only the images nothing is built on,
		// and asks first; with -a, every one no container uses. spawnah's
		// is always the latter and never asks, so it is asked for with -a.
		all := false
		for _, a := range rest {
			switch a {
			case "-a", "--all", "-af", "-fa":
				all = true
			case "-f", "--force":
			default:
				return nil, hint.New(fmt.Sprintf("image prune: unexpected argument %q", a), "spawnah image prune -a removes every disk and unpacked image nothing uses; it takes nothing else")
			}
		}
		if !all {
			return nil, hint.New("image prune removes every cached disk and unpacked image nothing uses, without asking",
				"say so with: spawnah image prune -a; spawnah image ls shows what each is used by")
		}
		return []string{"prune"}, nil
	}
	return nil, hint.New(fmt.Sprintf("unknown image command %q", args[1]), commands)
}

// cmdSpec runs the commands that work from a spec file.
func cmdSpec(e env, name string, args []string) int {
	// top is podman's name for ps with a name: the processes in one.
	// Messages name the command as it was typed.
	top, typed := name == "top", name
	if top {
		name = "ps"
	}
	fs := flag.NewFlagSet(typed, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	fs.BoolVar(&e.verbose, "v", false, "show the output of a command that failed")
	yes := new(bool)
	if name == "up" || name == "destroy" || name == "refresh" {
		// refresh never asks; it takes the flag so that a command line made
		// for up serves for it.
		yes = fs.Bool("y", false, "do not ask before destroying data")
	}
	if name == "plan" || name == "status" || name == "ps" || name == "stats" {
		fs.BoolVar(&e.json, "json", false, "print JSON, for a program to read")
	}
	format := new(string)
	if name == "inspect" {
		format = fs.String("format", "", "print each through this Go template, such as '{{.state}}'")
	}
	noStream := new(bool)
	if name == "stats" {
		noStream = fs.Bool("no-stream", false, "show the figures once, not refreshed until interrupted")
	}
	if name != "console" && name != "exec" && name != "logs" && name != "inspect" && name != "cp" && !startStop(name) {
		fs.Var((*names)(&e.selector), "l", "only the VMs with this label, as key=value; may be given more than once")
	}
	if name == "plan" || name == "up" {
		fs.Var((*names)(&e.replace), "replace", "a VM whose disk is built again, losing what is on it; may be given more than once")
	}
	escape := new(string)
	if name == "console" || name == "exec" {
		escape = fs.String("escape", "^]", "the key that detaches from a VM's console, as ^A or ^]")
	}
	var logs logsOpts
	if name == "logs" {
		fs.BoolVar(&logs.follow, "follow", false, "go on printing what comes")
		fs.BoolVar(&logs.follow, "F", false, "the same as --follow")
		fs.Func("n", "only the last this many lines, or all", logs.setTail)
		fs.Func("tail", "the same as -n", logs.setTail)
		fs.StringVar(&logs.since, "since", "", "only what came since this time, as journalctl takes it: \"-1h\", \"today\", \"2026-12-07 10:00\"")
		fs.BoolVar(&logs.timestamps, "t", false, "show when each line came")
		fs.BoolVar(&logs.timestamps, "timestamps", false, "the same as -t")
	}
	user := new(string)
	pipes, terminal, attach := new(bool), new(bool), new(bool)
	if name == "exec" {
		attach = fs.Bool("console", false, "attach to a VM's console, whatever its guest answers")
		user = fs.String("u", "", "who to run as in the container: root, or a user number; default the program's user")
		terminal = fs.Bool("t", false, "a terminal, even when this is not one")
		pipes = fs.Bool("i", false, "pipes, even on a terminal, unless -t is given too")
		args = podmanFlags(args)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	if name == "console" {
		if fs.NArg() != 1 {
			return e.fail(hint.New("console takes one VM name", "usage: spawnah console [-f FILE] [--escape '^A'] VM"))
		}
	} else if name == "exec" {
		if fs.NArg() == 0 {
			return e.fail(hint.New("exec takes a VM or container name", execUsage))
		}
	} else if name == "logs" {
		if fs.NArg() != 1 {
			return e.fail(hint.New("logs takes one VM or container name", logsUsage))
		}
	} else if startStop(name) {
		if fs.NArg() == 0 {
			return e.fail(hint.New(name+" takes the VMs and containers to "+name, "usage: spawnah %s [-f FILE] NAME...; spawnah up or down for all of them", name))
		}
	} else if top {
		if fs.NArg() != 1 {
			return e.fail(hint.New("top takes one VM or container name", "usage: spawnah top [-f FILE] [--json] VM|CONTAINER, flags before the name; spawnah ps lists them"))
		}
	} else if name == "cp" {
		if fs.NArg() != 2 {
			return e.fail(hint.New("cp takes where from and where to", cpUsage))
		}
	} else if name == "inspect" {
		if fs.NArg() == 0 {
			return e.fail(hint.New("inspect takes the VMs, containers or networks to show", inspectUsage))
		}
	} else if name == "stats" {
		// Any number of names, or none for all that are up.
	} else if name == "ps" {
		if fs.NArg() > 1 {
			return e.fail(hint.New(fmt.Sprintf("ps: unexpected argument %q", fs.Arg(1)), psUsage))
		}
	} else if fs.NArg() > 0 {
		return e.fail(hint.New(fmt.Sprintf("%s: unexpected argument %q", name, fs.Arg(0)), "flags go before any other argument"))
	}
	// logs is the journal's to allow: root, or a member of systemd-journal
	// or wheel.
	if name != "plan" && name != "status" && name != "logs" && name != "stats" && name != "inspect" && (name != "ps" || fs.NArg() == 1) && !e.root {
		return e.fail(hint.New(typed+" must be run as root", "run it with sudo"))
	}

	// SIGHUP too: a terminal that goes away must not leave what a command
	// cleans up as it ends, such as a decrypted login file.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	cfg, err := config.Load(*file)
	// Only the spec file itself being missing: a file the spec names, such
	// as a key, can be missing too.
	var missing *os.PathError
	if errors.As(err, &missing) && missing.Path == *file && errors.Is(missing, os.ErrNotExist) {
		return e.fail(hint.Wrap(err, "name the spec file with -f FILE"))
	}
	if err != nil {
		return e.fail(specError(*file, err))
	}
	// A login file that is encrypted is decrypted for the commands that use
	// one, into a file in memory that goes when the command ends.
	if resource.Encrypted(cfg.AuthFile) && (name == "plan" || name == "up" || name == "refresh") {
		plain, cleanup, err := e.decryptAuthFile(ctx, cfg.AuthFile)
		switch {
		case err == nil:
			defer cleanup()
			e.authPlain = plain
		case name == "plan":
			// A plan can still be made without it; it says what it could
			// not check.
			e.digest = func(context.Context, string, string) (string, error) {
				return "", fmt.Errorf("auth_file %s could not be decrypted: %w", cfg.AuthFile, err)
			}
		default:
			// Going on would pull with a file podman cannot read, and
			// settle for whatever copy of an image the host has.
			return e.fail(hint.Wrap(fmt.Errorf("auth_file %s could not be decrypted: %w", cfg.AuthFile, err),
				"encrypt it again on this host: (umask 077; systemd-creds encrypt --tpm2-pcrs= - %s)", cfg.AuthFile))
		}
	}
	if err := e.checkSelector(cfg); err != nil {
		return e.fail(err)
	}
	if name == "console" {
		// What exec --console now does.
		fmt.Fprintf(e.stderr, "spawnah: console is now: spawnah exec --console %s\n", fs.Arg(0))
		if _, ok := cfg.VMs[fs.Arg(0)]; !ok {
			return e.fail(hint.New(fmt.Sprintf("no VM %q in the spec", fs.Arg(0)), "the spec's VMs are: %s", strings.Join(vmNames(cfg), ", ")))
		}
		code, err := e.attach(cfg, fs.Arg(0), *escape)
		if err != nil {
			return e.fail(err)
		}
		return code
	}
	if name == "logs" {
		code, err := cmdLogs(ctx, e, cfg, fs.Arg(0), logs)
		if err != nil {
			return e.fail(err)
		}
		return code
	}
	if name == "cp" {
		if err := cmdCp(ctx, e, cfg, fs.Arg(0), fs.Arg(1)); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	if name == "inspect" {
		if err := cmdInspect(ctx, e, cfg, fs.Args(), *format); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	if name == "stats" {
		// JSON is one sample: a program asks again when it wants another.
		if err := cmdStats(ctx, e, cfg, fs.Args(), !*noStream && !e.json); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	if name == "ps" {
		if err := cmdPs(ctx, e, cfg, fs.Arg(0)); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	if name == "exec" {
		argv := fs.Args()[1:]
		if len(argv) > 0 && argv[0] == "--" {
			argv = argv[1:]
		}
		mode := console.Auto
		switch {
		case *terminal:
			mode = console.Terminal
		case *pipes:
			mode = console.Pipes
		}
		code, err := cmdExec(ctx, e, cfg, fs.Arg(0), argv, execOpts{user: *user, mode: mode, console: *attach, escape: *escape})
		if err != nil {
			return e.fail(err)
		}
		return code
	}
	// One command at a time changes a project. Two would each act on a plan
	// the other has since made untrue: a refresh that took minutes to build
	// a disk would write a unit from the spec as it was before an `up`.
	if (name == "up" || name == "refresh" || name == "down" || name == "destroy" || startStop(name)) && e.lockDir != "" {
		unlock, err := lockProject(e.lockDir, cfg.Project)
		if errors.Is(err, image.ErrBusy) {
			if name == "refresh" {
				// A timer's refresh that finds an `up` at work has nothing to add.
				fmt.Fprintf(e.stdout, "Another spawnah command is changing project %s; nothing was done.\n", cfg.Project)
				return exitOK
			}
			return e.fail(hint.New(fmt.Sprintf("another spawnah command is changing project %s", cfg.Project), "run it again when that has finished"))
		}
		if err != nil {
			return e.fail(err)
		}
		defer unlock()
	}
	if startStop(name) {
		code, err := cmdStartStop(ctx, e, cfg, name, fs.Args())
		if err != nil {
			return e.fail(err)
		}
		return code
	}
	code, err := map[string]func(context.Context, env, *config.Config, bool) (int, error){
		"plan": cmdPlan, "up": cmdUp, "refresh": cmdRefresh, "down": cmdDown, "destroy": cmdDestroy, "status": cmdStatus,
	}[name](ctx, e, cfg, *yes)
	if err != nil {
		return e.fail(err)
	}
	return code
}

// diskFormat is the format of a disk file to be copied, raw or qcow2, as
// qemu-img sees it. A qcow2 file that reads another file, a backing file or
// an external data file, is refused: copying it as root would put that
// other file in the VM's disk, whatever it is, and a guest can write such a
// header into a raw disk of its own.
func diskFormat(ctx context.Context, run image.Runner, path string) (string, error) {
	out, err := run(ctx, "qemu-img", "info", "--output=json", path)
	if err != nil {
		return "", err
	}
	var info struct {
		Format   string `json:"format"`
		Backing  string `json:"backing-filename"`
		Specific struct {
			Data struct {
				DataFile string `json:"data-file"`
			} `json:"data"`
		} `json:"format-specific"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return "", fmt.Errorf("qemu-img info: %w", err)
	}
	switch {
	case info.Format != "raw" && info.Format != "qcow2":
		return "", fmt.Errorf("%s is a %q disk; spawnah copies raw and qcow2", path, info.Format)
	case info.Backing != "":
		return "", hint.New(fmt.Sprintf("%s reads a backing file, %s", path, info.Backing),
			"flatten it into a file of its own first: qemu-img convert -O qcow2 %s FLAT.qcow2", path)
	case info.Specific.Data.DataFile != "":
		return "", fmt.Errorf("%s keeps its data in another file, %s; flatten it first", path, info.Specific.Data.DataFile)
	}
	return info.Format, nil
}

// names is a flag that may be given more than once, each time with one name.
type names []string

func (n *names) String() string { return strings.Join(*n, ",") }

func (n *names) Set(v string) error {
	if v == "" {
		return errors.New("a name is needed")
	}
	*n = append(*n, v)
	return nil
}

// diff is the plan for the spec, with the VMs named by --replace replaced,
// and only for the VMs that -l picks out, if it was given.
func (e env) diff(cfg *config.Config, desired []resource.Resource, existing []host.Existing) (actions []plan.Action, held int, err error) {
	for _, name := range e.replace {
		if _, ok := cfg.VMs[name]; !ok {
			return nil, 0, hint.New(fmt.Sprintf("--replace %s: the spec has no VM of that name", name),
				"its VMs are: %s", strings.Join(vmNames(cfg), ", "))
		}
		if !e.picked(cfg, resource.KindVM, name) {
			return nil, 0, hint.New(fmt.Sprintf("--replace %s: the VM is not one that -l picks out", name), "give it the labels, or leave -l out")
		}
	}
	if len(e.selector) == 0 {
		return plan.DiffReplacing(desired, existing, e.replace), 0, nil
	}
	var want []resource.Resource
	for _, r := range desired {
		if e.picked(cfg, r.Kind, r.Name) {
			want = append(want, r)
		}
	}
	var have []host.Existing
	for _, x := range existing {
		if e.picked(cfg, x.Kind, x.Name) {
			have = append(have, x)
		}
	}
	// Nothing outside what is picked is deleted, since nothing outside it is
	// planned for. A network is made or started for the VMs and containers
	// on it, but not changed: a change restarts every one on it, picked or
	// not.
	for _, a := range plan.DiffReplacing(want, have, e.replace) {
		if a.Kind() == resource.KindNetwork && a.Op != plan.Create && a.Op != plan.Start {
			fmt.Fprintf(e.stderr, "note: %s is left as it is with -l: changing it restarts the VMs and containers on it; run without -l for it\n", a.ID())
			held++
			continue
		}
		actions = append(actions, a)
	}
	return actions, held, nil
}

// checkSelector refuses a -l that is not key=value, or that picks out no VM
// of the spec: a typo would otherwise plan nothing and look like a host that
// matches.
func (e env) checkSelector(cfg *config.Config) error {
	if len(e.selector) == 0 {
		return nil
	}
	for _, s := range e.selector {
		if key, _, ok := strings.Cut(s, "="); !ok || key == "" {
			return hint.New(fmt.Sprintf("-l %q: not a label", s), "give it as key=value, such as -l role=ci")
		}
	}
	for _, name := range vmNames(cfg) {
		if v := cfg.VMs[name]; v.Matches(e.selector) {
			return nil
		}
	}
	for _, ct := range cfg.Containers {
		if ct.Matches(e.selector) {
			return nil
		}
	}
	return hint.New(fmt.Sprintf("-l %s: no VM or container of the spec has those labels", strings.Join(e.selector, " -l ")),
		"labels are under vm.NAME.labels and container.NAME.labels in the spec")
}

// picked reports whether -l, if given, picks out a resource: a VM with all
// its labels, or a network such a VM is on. A VM the spec no longer has is
// never picked.
func (e env) picked(cfg *config.Config, kind resource.Kind, name string) bool {
	if len(e.selector) == 0 {
		return true
	}
	switch kind {
	case resource.KindVM:
		v, ok := cfg.VMs[name]
		return ok && v.Matches(e.selector)
	case resource.KindContainer:
		ct, ok := cfg.Containers[name]
		return ok && ct.Matches(e.selector)
	}
	for _, vm := range vmNames(cfg) {
		v := cfg.VMs[vm]
		if v.Matches(e.selector) && slices.Contains(v.Networks, name) {
			return true
		}
	}
	for _, ct := range cfg.Containers {
		if ct.Matches(e.selector) && slices.Contains(ct.Networks, name) {
			return true
		}
	}
	return false
}

// pickedVMs is what exists of the VMs that -l picks out, or everything that
// exists without it.
func (e env) pickedVMs(cfg *config.Config, existing []host.Existing) []host.Existing {
	if len(e.selector) == 0 {
		return existing
	}
	var out []host.Existing
	for _, x := range existing {
		if x.Kind != resource.KindNetwork && e.picked(cfg, x.Kind, x.Name) {
			out = append(out, x)
		}
	}
	return out
}

// discover returns the project's resources on this host with their run state.
func discover(ctx context.Context, e env, project string) ([]host.Existing, error) {
	existing, err := host.Discover(e.unitDir, project)
	if err != nil {
		return nil, err
	}
	for i := range existing {
		existing[i].Active = e.systemd.State(ctx, existing[i].UnitName()) == "active"
		existing[i].Disabled = e.systemd.Disabled(ctx, existing[i].UnitName())
	}
	return existing, nil
}

// lookUp asks the image's registry, and not for long: a plan that waits on a
// registry that does not answer is worse than one that could not check.
func lookUp(ctx context.Context, image, authFile string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return registry.Digest(ctx, http.DefaultClient, image, authFile)
}

// resolved is the spec's resources with each VM's and container's image
// looked up, so the
// plan can tell a tag that has moved. An image that cannot be looked up is
// said so and planned as if it had not moved: `up` works without a network,
// and a registry's bad day must not stop a plan.
//
// Only the images of the kinds named are looked up: `refresh` acts on VMs
// alone, and a container's registry being down is nothing for it to report.
func (e env) resolved(ctx context.Context, cfg *config.Config, kinds ...resource.Kind) (desired []resource.Resource, unchecked int) {
	desired = resource.FromConfig(cfg)
	if e.digest == nil {
		return desired, 0
	}
	// All of them together get no longer than a registry that is not there
	// would take for two.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	digests := map[string]string{}
	for i := range desired {
		// A name with a digest in it cannot come to mean something else. One
		// under "localhost/", where podman keeps images built on this host,
		// is asked of root's podman: building it again gives it a new
		// digest, as a registry's tag that moved.
		var ref string
		switch {
		case !slices.Contains(kinds, desired[i].Kind):
		case desired[i].Kind == resource.KindVM:
			ref = desired[i].VM.Image
		case desired[i].Kind == resource.KindContainer:
			ref = desired[i].Container.Image
		}
		if ref == "" || strings.Contains(ref, "@sha256:") {
			continue
		}
		digest, done := digests[ref]
		if !done {
			var err error
			switch {
			case image.IsLocal(ref) && !e.root:
				// Another user's podman has images of its own, not root's.
				err = errors.New("only root's podman has the images spawnah builds from; run it with sudo")
			case image.IsLocal(ref):
				digest, err = image.LocalDigest(ctx, e.run, ref)
			default:
				digest, err = e.digest(ctx, ref, e.authFile(cfg))
			}
			if err != nil {
				fmt.Fprintf(e.stderr, "note: could not check whether %s has moved: %v\n", ref, err)
				if h := hint.Of(err); h != "" {
					fmt.Fprintf(e.stderr, "hint: %s\n", h)
				}
				unchecked++
			}
			digests[ref] = digest
		}
		desired[i].ImageDigest = digest
	}
	return desired, unchecked
}

func (e env) applier(cfg *config.Config) *apply.Applier {
	logf := func(format string, a ...any) { fmt.Fprintf(e.stdout, format+"\n", a...) }
	builder := &image.Builder{
		Run: e.run, CacheDir: e.cacheDir,
		AuthFile: e.authFile(cfg), AuthName: cfg.AuthFile, Logf: logf,
	}
	return &apply.Applier{
		Systemd: e.systemd,
		Base: func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error) {
			var opts image.Options
			if in := vm.Install; in != nil {
				opts = image.Options{Filesystem: in.Filesystem, Bootloader: in.Bootloader, Composefs: in.Composefs, KernelArgs: in.KernelArgs}
			}
			return builder.Base(ctx, vm.Image, vm.Disk, opts, mustPull)
		},
		Tree: func(ctx context.Context, name string, mustPull bool) (image.Tree, string, error) {
			t, err := builder.Tree(ctx, name, mustPull)
			return t, t.Root(e.cacheDir), err
		},
		TreeDir: filepath.Join(e.cacheDir, image.TreeDir),
		Convert: func(ctx context.Context, src, dst string) error {
			format, err := diskFormat(ctx, e.run, src)
			if err != nil {
				return err
			}
			_, err = e.run(ctx, "qemu-img", "convert", "-q", "-f", format, "-O", "raw", src, dst)
			return err
		},
		NetDown:  network.Down,
		IsBridge: network.IsBridge,
		SafeProgram: func(path string) error {
			if e.checkBin == nil {
				return nil
			}
			// As written and as it resolves: a link, in the path or at its
			// end, must not lead out of what root alone can change.
			err := e.checkBin(path)
			if err == nil {
				var real string
				if real, err = filepath.EvalSymlinks(path); err == nil && real != path {
					err = e.checkBin(real)
				}
			}
			if err == nil {
				return nil
			}
			// The same test as for spawnah's own binary, with the advice
			// that fits a program of the operator's.
			return hint.New(err.Error(), "make the program and every directory above it root's own, and writable by nobody else")
		},
		Decrypts: func(ctx context.Context, name, path string) error {
			_, err := e.run(ctx, "systemd-creds", "decrypt", "--no-ask-password", "--name="+name, path, "/dev/null")
			return err
		},
		Unit:         unit.Options{Bin: e.bin, UnitDir: e.unitDir},
		Logf:         logf,
		Root:         e.dataRoot,
		LeaveStopped: e.leaveStopped,
	}
}

func cmdPlan(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	desired, unchecked := e.resolved(ctx, cfg, resource.KindVM, resource.KindContainer)
	e.builtHere(cfg, existing)
	actions, held, err := e.diff(cfg, desired, existing)
	if err != nil {
		return exitError, err
	}
	e.noteUnrecorded(desired, existing)
	e.render(actions, unchecked, held)
	if len(actions) > 0 {
		return exitChanges, nil
	}
	return exitOK, nil
}

// builtHere fills in what a VM's disk or a container's unpacked image was
// made from, where its unit has none on record but it was made from an image
// built on this host: the cache's note of it says, as podman had it then,
// which is what is asked of podman now. Such a unit was written before
// spawnah checked these images; with this, a rebuild since is seen, and one
// that is not costs nothing. Only root can read the cache.
func (e env) builtHere(cfg *config.Config, existing []host.Existing) {
	var disks []image.Cached
	var trees []image.Tree
	for i, x := range existing {
		var ref string
		switch x.Kind {
		case resource.KindVM:
			if v, ok := cfg.VMs[x.Name]; ok {
				ref = v.Image
			}
		case resource.KindContainer:
			if ct, ok := cfg.Containers[x.Name]; ok {
				ref = ct.Image
			}
		}
		if x.ImageDigest != "" || x.Base == "" || !image.IsLocal(ref) {
			continue
		}
		if disks == nil && trees == nil {
			disks, _ = image.List(e.cacheDir)
			trees, _ = image.Trees(e.cacheDir)
		}
		for _, d := range disks {
			if x.Kind == resource.KindVM && d.Name == x.Base && d.Image == ref {
				existing[i].ImageDigest = d.Digest
			}
		}
		for _, t := range trees {
			if x.Kind == resource.KindContainer && t.Name == x.Base && t.Image == ref {
				existing[i].ImageDigest = t.Digest
			}
		}
	}
}

// noteUnrecorded says which VMs a moved tag would not be seen for: a disk
// built while the image could not be looked up has nothing on record to
// compare with what the registry says now. Recording what podman had then
// would not do: it can differ from the registry's for the same image, and a
// difference reads as a move, which rebuilds the disk.
func (e env) noteUnrecorded(desired []resource.Resource, existing []host.Existing) {
	for _, d := range desired {
		if d.Kind != resource.KindVM || d.ImageDigest == "" {
			continue
		}
		for _, x := range existing {
			// An ephemeral VM is given a new disk instead: see plan.Diff.
			if x.Kind == resource.KindVM && x.Name == d.Name && x.ImageDigest == "" && x.DiskHash == d.DiskHash &&
				(d.VM == nil || !d.VM.Ephemeral || x.Hash != d.Hash || !x.Active) {
				fmt.Fprintf(e.stderr, "note: vm.%s: what its disk was built from is not on record (%s could not be looked up then), so a moved tag is not seen until the disk is next rebuilt\n", d.Name, d.VM.Image)
			}
		}
	}
}

// render prints a plan. One with nothing in it only says the host matches
// the spec if every image could be looked up: otherwise that is not known.
func (e env) render(actions []plan.Action, unchecked, held int) {
	if e.json {
		type action struct {
			ID      string   `json:"id"`
			Kind    string   `json:"kind"`
			Name    string   `json:"name"`
			Op      string   `json:"op"`
			Changes []string `json:"changes,omitempty"`
			// LosesData: the action rebuilds or removes a VM's disk.
			LosesData bool `json:"loses_data"`
		}
		out := struct {
			Actions []action `json:"actions"`
			// Unchecked counts the images that could not be looked up: with
			// any, no actions does not mean the host matches the spec.
			Unchecked int `json:"unchecked_images"`
			// HeldBack counts the changes -l left out: with any, no actions
			// does not mean the host matches the spec either.
			HeldBack int `json:"held_back,omitempty"`
		}{Actions: []action{}, Unchecked: unchecked, HeldBack: held}
		for _, a := range actions {
			name := ""
			if a.Desired != nil {
				name = a.Desired.Name
			} else if a.Existing != nil {
				name = a.Existing.Name
			}
			out.Actions = append(out.Actions, action{a.ID(), kindWord(a.ID()), name, a.Op.String(), a.Changes, a.Destructive()})
		}
		_ = writeJSON(e.stdout, out)
		return
	}
	if len(actions) == 0 && held > 0 {
		fmt.Fprintf(e.stdout, "No changes for the VMs picked out. %d change(s) to their networks are left for a run without -l.\n", held)
		return
	}
	if len(actions) == 0 && unchecked > 0 {
		fmt.Fprintf(e.stdout, "No changes found, but %d image(s) could not be checked: whether they have moved is not known.\n", unchecked)
		return
	}
	plan.Render(e.stdout, actions)
}

// dropSuperseded removes the cached disks named, where no VM on the host is
// on record as copied from one any more. A VM that has moved to a new image
// has no use for the disk of the old, and with a tag that moves often and a
// timer that follows it, the old ones would otherwise pile up without end.
// It is done only if the cache can be had alone, and never fails a command
// that has otherwise worked: `spawnah images prune` removes what is left.
func (e env) dropSuperseded(names []string) {
	if e.cacheDir == "" || len(names) == 0 {
		return
	}
	unlock, err := image.Lock(e.cacheDir, true)
	if err != nil {
		return
	}
	defer unlock()
	guests, err := host.DiscoverGuests(e.unitDir)
	if err != nil {
		return
	}
	used := map[string]bool{}
	for _, g := range guests {
		used[g.Base] = true
	}
	cached, err := image.List(e.cacheDir)
	if err != nil {
		return
	}
	for _, c := range cached {
		if slices.Contains(names, c.Name) && !used[c.Name] && image.Remove(e.cacheDir, c.Name) == nil {
			fmt.Fprintf(e.stdout, "removed the cached disk %s, which no VM is copied from any more\n", c.Name)
		}
	}
	trees, err := image.Trees(e.cacheDir)
	if err != nil {
		return
	}
	for _, t := range trees {
		if slices.Contains(names, t.Name) && !used[t.Name] && image.RemoveTree(e.cacheDir, t.Name) == nil {
			fmt.Fprintf(e.stdout, "removed the unpacked %s, which no container runs from any more\n", t.Image)
		}
	}
}

// superseded names the cached disks that the VMs of these actions were
// copied from before a new one took their place, and the unpacked images
// the containers of these actions, changed or removed, ran from. Any that a
// container still runs from is kept: after a change not to the image, the
// container itself.
func superseded(actions []plan.Action) []string {
	var names []string
	for _, a := range actions {
		if (a.Op == plan.Refresh || a.Op == plan.Replace ||
			(a.Op == plan.Update || a.Op == plan.Delete) && a.Kind() == resource.KindContainer) &&
			a.Existing != nil && a.Existing.Base != "" {
			names = append(names, a.Existing.Base)
		}
	}
	return names
}

// cmdRefresh applies the part of a plan that can be left to a timer: new
// disks for ephemeral VMs whose image has moved. It stops nothing and loses
// nothing, so it asks nothing; everything else in the plan is `up`'s.
func cmdRefresh(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	e.leaveStopped = true
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	desired, unchecked := e.resolved(ctx, cfg, resource.KindVM)
	e.builtHere(cfg, existing)
	all, _, err := e.diff(cfg, desired, existing)
	if err != nil {
		return exitError, err
	}
	var actions []plan.Action
	rest := 0
	for _, a := range all {
		if a.Op == plan.Refresh {
			actions = append(actions, a)
		} else {
			rest++
		}
	}
	if len(actions) > 0 {
		// The units are written again, with this binary in them.
		if e.checkBin != nil {
			if err := e.checkBin(e.bin); err != nil {
				return exitError, err
			}
		}
		plan.Render(e.stdout, actions)
		fmt.Fprintln(e.stdout)
		if err := e.applyLocked(ctx, cfg, actions); err != nil {
			return exitError, err
		}
		e.dropSuperseded(superseded(actions))
		fmt.Fprintln(e.stdout, "\nDone.")
	}
	if rest > 0 {
		fmt.Fprintf(e.stdout, "%d other change(s) are left for spawnah up; spawnah plan shows them.\n", rest)
	}
	// Looking images up is all this command is for: one that could not be
	// is a failure, or a timer would go on reporting success for ever with
	// a registry it cannot reach.
	if unchecked > 0 {
		return exitError, hint.New(fmt.Sprintf("%d image(s) could not be looked up, so their VMs were not checked", unchecked),
			"the notes above say why")
	}
	if len(actions) == 0 {
		fmt.Fprintln(e.stdout, "No ephemeral VM's image has moved.")
	}
	return exitOK, nil
}

func cmdUp(ctx context.Context, e env, cfg *config.Config, yes bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	desired, unchecked := e.resolved(ctx, cfg, resource.KindVM, resource.KindContainer)
	// A spec with nothing in it is far more often a wrong or half-written
	// file than a wish to remove everything, and destroy exists for that.
	if len(desired) == 0 && len(existing) > 0 {
		return exitError, hint.New(
			fmt.Sprintf("the spec defines no resources, but project %q has %d on this host; nothing was changed", cfg.Project, len(existing)),
			"to remove them, run: spawnah destroy")
	}
	e.builtHere(cfg, existing)
	actions, held, err := e.diff(cfg, desired, existing)
	if err != nil {
		return exitError, err
	}
	e.noteUnrecorded(desired, existing)
	e.render(actions, unchecked, held)
	if len(actions) == 0 {
		return exitOK, nil
	}
	if e.checkBin != nil {
		if err := e.checkBin(e.bin); err != nil {
			return exitError, err
		}
	}
	if !confirm(e, actions, yes) {
		return exitError, errNotConfirmed
	}
	fmt.Fprintln(e.stdout)
	if err := e.applyLocked(ctx, cfg, actions); err != nil {
		return exitError, err
	}
	e.dropSuperseded(superseded(actions))
	fmt.Fprintln(e.stdout, "\nDone.")
	return exitOK, nil
}

func cmdDown(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	// With -l only the VMs picked out are stopped, and no network.
	if err := e.applier(cfg).Down(ctx, e.pickedVMs(cfg, existing)); err != nil {
		return exitError, err
	}
	return exitOK, nil
}

func cmdDestroy(ctx context.Context, e env, cfg *config.Config, yes bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	// With -l only the VMs picked out go, and no network: others may be on it.
	actions := plan.DestroyAll(e.pickedVMs(cfg, existing))
	plan.Render(e.stdout, actions)
	if len(actions) > 0 {
		if !confirm(e, actions, yes) {
			return exitError, errNotConfirmed
		}
		fmt.Fprintln(e.stdout)
	}
	a := e.applier(cfg)
	if err := a.Apply(ctx, actions); err != nil {
		return exitError, err
	}
	// The images its containers ran from go with them, if nothing else runs
	// from them; its VMs' disks are kept for the next VM like them.
	e.dropSuperseded(superseded(actions))
	if len(e.selector) > 0 {
		return exitOK, nil
	}
	return exitOK, a.CleanProject(cfg.Project)
}

var errNotConfirmed = hint.New("nothing was changed: this plan destroys data and was not confirmed",
	"answer \"yes\" at the question, or pass -y to skip it")

// confirm asks before a plan that destroys data, unless -y was given.
func confirm(e env, actions []plan.Action, yes bool) bool {
	var losing []string
	for _, a := range actions {
		if a.Destructive() {
			losing = append(losing, a.ID())
		}
	}
	if len(losing) == 0 {
		return true
	}
	// How many, and which, is said either way: a spec that lost most of its
	// VMs to a bad edit makes a plan that looks like any other.
	what := fmt.Sprintf("the disks of %d VMs", len(losing))
	if len(losing) == 1 {
		what = "the disk of 1 VM"
	}
	what += " (" + strings.Join(losing, ", ") + ")"
	if yes {
		fmt.Fprintf(e.stdout, "\nThis destroys %s, and -y was given.\n", what)
		return true
	}
	fmt.Fprintf(e.stdout, "\nThis destroys %s. Type \"yes\" to continue: ", what)
	line, _ := bufio.NewReader(e.stdin).ReadString('\n')
	return strings.TrimSpace(line) == "yes"
}

func cmdStatus(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	rows := e.statusRows(ctx, cfg)
	if e.json {
		return exitOK, writeJSON(e.stdout, struct {
			Project   string      `json:"project"`
			Resources []statusRow `json:"resources"`
		}{cfg.Project, rows})
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RESOURCE\tSTATE\tRESTARTS\tADDRESS")
	var notes []string
	for _, row := range rows {
		restarts, addr := "-", "-"
		if row.Restarts != nil {
			restarts = strconv.Itoa(*row.Restarts)
		}
		switch {
		case row.Subnet != "":
			addr = row.Subnet
		case row.Address != "":
			addr = row.Address
		case row.awaited:
			addr = "no lease yet"
		case row.MAC != "":
			addr = "mac " + row.MAC
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", row.ID, row.State, restarts, addr)
		notes = append(notes, row.Notes...)
	}
	if err := w.Flush(); err != nil {
		return exitError, err
	}
	for i, n := range notes {
		if i == 0 {
			fmt.Fprintln(e.stdout)
		}
		fmt.Fprintln(e.stdout, n)
	}
	return exitOK, nil
}

// statusRows is what status shows of each of the spec's resources that -l
// picks out: its state, address and notes.
func (e env) statusRows(ctx context.Context, cfg *config.Config) []statusRow {
	rows := []statusRow{}
	// A running VM has the MAC its unit was installed with, which is not
	// the spec's if that was edited since.
	installed := map[string]string{}
	// Its credential commands are likewise the ones its unit has, in the
	// order the unit has them.
	commands := map[string][]string{}
	if existing, err := host.Discover(e.unitDir, cfg.Project); err == nil {
		for _, x := range existing {
			var vm resource.VM
			if x.Kind == resource.KindVM && json.Unmarshal([]byte(x.Spec), &vm) == nil {
				installed[x.Name] = vm.MAC
				for name := range vm.CredentialCommands {
					commands[x.Name] = append(commands[x.Name], name)
				}
				sort.Strings(commands[x.Name])
			}
		}
	}
	for _, r := range resource.FromConfig(cfg) {
		if !e.picked(cfg, r.Kind, r.Name) || e.running && r.Kind == resource.KindNetwork {
			continue
		}
		st := "absent"
		row := statusRow{ID: r.ID(), Kind: kindWord(r.ID()), Name: r.Name}
		if _, err := os.Stat(unit.Path(r.Project, r.Kind, r.Name, unit.Options{UnitDir: e.unitDir})); err == nil {
			st = e.systemd.State(ctx, r.UnitName())
			n, failed := e.systemd.Health(ctx, r.UnitName())
			if n >= 0 {
				row.Restarts = &n
			}
			var said []string
			// systemd keeps the outcome of a command's last run only, so a
			// failure here is why the VM is not up now.
			for _, f := range failed {
				if f.index < 0 {
					said = append(said, fmt.Sprintf("%s: %s; see which with: journalctl -e -u %s", r.ID(), f.how, r.UnitName()))
					continue
				}
				name := "(unknown)"
				if names := commands[r.Name]; r.Kind == resource.KindVM && f.index < len(names) {
					name = names[f.index]
				}
				said = append(said, fmt.Sprintf("%s: the command for credential %s failed (%s) at %s; see why with: journalctl -e -u %s",
					r.ID(), name, f.how, f.when, r.UnitName()))
			}
			// The VM's own note says more: since when it has been in
			// trouble, and what last went wrong, at any point in its loop
			// of tries. It is root's to read; another user gets what
			// systemd says, above. A note is only news while the VM is
			// down and still being tried.
			if t, ok := readTrouble(resource.TroubleFile(r.Project, r.Name)); ok && r.Kind == resource.KindVM &&
				!t.Since.IsZero() && st != "inactive" &&
				// A VM held to its guest's report is in trouble while it
				// runs too, for as long as the guest has not said it is well.
				(st == "active" && r.VM.HealthyStatus != "" || st != "active" && time.Since(t.Last) < staleTrouble) {
				again := "it is tried again, more slowly the longer this lasts"
				if r.VM.Restart == "never" && st != "active" {
					again = "with restart = \"never\" it is not tried again until spawnah up or systemctl start"
				}
				said = []string{fmt.Sprintf("%s has been in trouble since %s (%s); %s",
					r.ID(), t.Since.Local().Format("2006-01-02 15:04:05"), t.Error, again)}
			}
			// systemd forgets its outcomes when it reloads its units, which
			// any `up` makes it do. A unit that is down still gets a pointer.
			switch {
			case len(said) > 0:
			case st == "failed":
				said = []string{fmt.Sprintf("%s is not up; see why with: journalctl -e -u %s", r.ID(), r.UnitName())}
			case st == "activating":
				// Most often a VM between two runs, or one still starting.
				said = []string{fmt.Sprintf("%s is starting, or between a stop and its next start; if it stays so, see why with: journalctl -e -u %s", r.ID(), r.UnitName())}
			}
			row.Notes = said
		}
		if e.running && st != "active" {
			continue
		}
		row.State = st
		switch {
		case r.Kind == resource.KindNetwork:
			row.Subnet = r.Network.Subnet.String()
		case r.Kind == resource.KindContainer && len(r.Container.NICs) == 0:
			// On the host's network the host's address is its own; on one
			// of the host's it has the one it was given.
			if hl := r.Container.HostLink; hl != nil {
				row.Address, _, _ = strings.Cut(hl.Address, "/")
			}
		case r.Kind == resource.KindContainer:
			// The first interface's, which it was given before it started.
			nic := r.Container.NICs[0]
			row.MAC = nic.MAC
			if st == "active" {
				row.Address = leasedAddress(r.Project, nic.Network, nic.MAC)
			}
		case st == "active" && r.VM.Network != "":
			row.MAC = installed[r.Name]
			row.Address = leasedAddress(r.Project, r.VM.Network, installed[r.Name])
			row.awaited = row.Address == ""
		case r.VM.HostBridge != "":
			// Its address comes from the host's network; the MAC is what
			// a reservation there is made for.
			row.MAC = r.VM.MAC
		}
		rows = append(rows, row)
	}
	return rows
}

// statusRow is what `status` knows of one resource. With --json it is
// printed as it is; the names are part of spawnah's interface.
type statusRow struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	// State is systemd's word for the unit, or "absent" for a resource the
	// host does not have.
	State string `json:"state"`
	// Restarts is left out when systemd could not be asked.
	Restarts *int `json:"restarts,omitempty"`
	// Address is the VM's or container's lease on one of the spec's
	// networks.
	Address string `json:"address,omitempty"`
	MAC     string `json:"mac,omitempty"`
	// Subnet is a network's.
	Subnet string   `json:"subnet,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	// awaited: the VM is up on a network of the spec's and has no lease yet.
	awaited bool
}

// kindWord is a resource's kind as the spec and the plan write it, "vm" or
// "network": the first part of its ID.
func kindWord(id string) string {
	kind, _, _ := strings.Cut(id, ".")
	return kind
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// rootOwned refuses a spawnah binary that someone other than root could
// replace. The units run it as root at every start, so a binary in a home
// directory would hand root to whoever can write there.
func rootOwned(bin string) error {
	for p := bin; ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return hint.New(
				fmt.Sprintf("the units would run %s as root, and a user other than root can change %s", bin, p),
				"install spawnah where only root can write, such as /usr/local/bin, and run that copy")
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// specError puts a spec's problems under one cause line, so that several of
// them still read as one error.
func specError(file string, err error) error {
	joined, ok := err.(interface{ Unwrap() []error }) //nolint:errorlint // Load returns the joined error itself
	if !ok || len(joined.Unwrap()) < 2 {
		return fmt.Errorf("%s: %w", file, err)
	}
	problems := joined.Unwrap()
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d problems in the spec", file, len(problems))
	for _, p := range problems {
		fmt.Fprintf(&b, "\n  %v", p)
	}
	return hint.New(b.String(), "fix them and run the command again")
}

// cmdConsole attaches the terminal to a VM's console until it is detached.
// attach attaches this terminal to a VM's console until the escape key.
func (e env) attach(cfg *config.Config, vm, escape string) (int, error) {
	detach, err := console.ParseKey(escape)
	if err != nil {
		return exitError, hint.Wrap(fmt.Errorf("--escape: %w", err), "the default is ^]; inside screen or tmux, pick a key they do not use")
	}
	in, ok := e.stdin.(*os.File)
	if !ok {
		return exitError, hint.New("the console needs a terminal or a file as its input", "run it from a terminal")
	}
	err = console.Attach(console.SocketPath(resource.MachineName(cfg.Project, vm)), in, e.stdout, detach)
	if errors.Is(err, console.ErrNotRunning) {
		return exitError, hint.Wrap(err, "start it with: spawnah up")
	}
	if err != nil {
		return exitError, err
	}
	return exitOK, nil
}

func vmNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.VMs))
	for name := range cfg.VMs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// leasedAddress is the address a spec's network leased to the card or
// interface with the MAC. Empty if it has none yet.
func leasedAddress(project, netName, mac string) string {
	leases, err := network.ReadLeases(resource.LeaseFile(project, netName))
	if err != nil {
		return ""
	}
	for _, l := range leases {
		if l.MAC == mac {
			return l.IP.String()
		}
	}
	return ""
}

// lockProject takes the project's lock, or says image.ErrBusy at once if
// another command has it.
func lockProject(dir, project string) (unlock func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock-"+project), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a validated project name
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a descriptor fits an int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, image.ErrBusy
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// applyLocked applies a plan while holding the disk cache shared, so that
// nothing prunes a disk between its being asked for and being recorded.
func (e env) applyLocked(ctx context.Context, cfg *config.Config, actions []plan.Action) error {
	if e.cacheDir != "" {
		unlock, err := image.Lock(e.cacheDir, false)
		if err != nil {
			return err
		}
		defer unlock()
	}
	return e.applier(cfg).Apply(ctx, actions)
}

// authFile is the login file to pull and look images up with: the spec's,
// or the decrypted copy of it.
func (e env) authFile(cfg *config.Config) string {
	if e.authPlain != "" {
		return e.authPlain
	}
	return cfg.AuthFile
}

// decryptAuthFile has systemd-creds decrypt a login file and returns the
// path of the plain copy, which is in memory and for root only, and what
// removes it. The name the file was encrypted under is not checked: it is
// used here as a file, not as a named credential. --no-ask-password keeps a
// user's `plan` from stopping to ask for one.
func (e env) decryptAuthFile(ctx context.Context, path string) (plain string, cleanup func(), err error) {
	if e.run == nil || e.tmpDir == "" {
		return "", nil, errors.New("nothing to decrypt it with")
	}
	// A copy left by a command that was killed is of no use to anyone.
	stale, _ := filepath.Glob(filepath.Join(e.tmpDir, "spawnah-auth-*"))
	for _, old := range stale {
		if info, err := os.Stat(old); err == nil && time.Since(info.ModTime()) > time.Hour {
			_ = os.Remove(old)
		}
	}
	data, err := e.run(ctx, "systemd-creds", "decrypt", "--no-ask-password", "--name=", path, "-")
	if err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(e.tmpDir, "spawnah-auth-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.Remove(f.Name()) }
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return f.Name(), cleanup, nil
}
