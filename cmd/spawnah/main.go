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
	"io/fs"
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

	iapi "github.com/defrostediceman/spawnah/internal/api"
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
	"github.com/defrostediceman/spawnah/internal/vmspawn"
)

// Set by the build (see the justfile).
var (
	version = "dev"
	commit  = "unknown"
)

const defaultSpec = "spawnah.toml"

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
            moved, for its next start, and restart each running container
            whose image is all that has moved: what a timer can run unattended
  down      Stop everything in the spec's project, keeping disks
  destroy   Remove everything in the spec's project, disks included
  start     Start the VMs and containers named: spawnah start NAME...
  stop      Stop the VMs and containers named, until they are started
            again, by start or by up, or with --until-boot only until the
            host next boots: spawnah stop [--until-boot] NAME...
  restart   Restart the VMs and containers named, or start them
  status    Show installed resources, their state and addresses; with -f,
            show the spec's resources instead
  ps        Show installed VMs and containers that are up; with one's name,
            the processes running in it: spawnah ps [VM|CONTAINER]
  top       The processes running in a VM or container, as ps NAME
  cp        Copy a file or directory between the host and a running
            container: spawnah cp [-f FILE] SRC DEST, one of them NAME:PATH
  config    Print the spec as spawnah reads it, each VM's template filled
            in: spawnah config [-f FILE]
  export    Print the spec as plain systemd files, to put on a host that
            does not have spawnah, or in its image: networkd's for networks,
            nspawn's for containers, a vmspawn service for each VM; with
            -o DIR, write them under DIR:
            spawnah export [-f FILE] [--arch arm64] [--base-dir DIR]
            [-o DIR [--replace]] [NAME...];
            --base-dir is where relative paths in the spec start on that host;
            --replace writes over the files an earlier export wrote, and
            removes those of what the spec no longer has
  convert   Print podman kube YAML, as podman kube generate writes it, as
            a spawnah spec, and on standard error what is not converted:
            spawnah convert [--project NAME] FILE|-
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
            "spawnah images rm NAME..." the disks, unpacked images or
            imports named; podman's "image ls", "image rm", "rmi" and
            "image prune -a" do the same. Imports go only with images rm
  import    Take a raw or qcow2 disk file in, by its sha256, for a VM's
            disk_import: spawnah import [--digest sha256:HEX]
            [--size BYTES] [--json] FILE
  api       Turn on or off the local Varlink API, for programs that are
            not root: spawnah api enable|disable
  check     Check that this host has what spawnah needs
  completion
            Print a shell's completion script: spawnah completion
            bash|zsh|fish
  update    Download the latest release with gh, verify its provenance and
            Sigstore signature, and replace this binary
  version   Print the version

Flags:
  -f FILE   Spec file (default "spawnah.toml"). With no spec there and no
            -f, the commands that take names find them among what is
            installed, as spawnah ps shows them: web, vm.web or lab/vm.web
  --json    plan, status, ps, stats: print JSON, for a program to read
  --check   status: print only what is wrong, and exit 2 if anything is
  --replace VM
            plan, up: build the VM's disk again from its image, losing
            what is on it; may be given more than once
  -l KEY=VALUE
            Only the VMs with this label, and the networks they are on;
            may be given more than once, and a VM needs all of them
  -e ENV    Only the VMs of this environment: -l env=ENV
  -y        up, destroy: do not ask before destroying data
  -v        Show the output of a command that failed
`

type state interface {
	apply.Systemd
	State(ctx context.Context, unit string) string
	Disabled(ctx context.Context, unit string) bool
	// Health is how often systemd has restarted the unit (-1 if unknown), and
	// the credential commands whose last run failed.
	Health(ctx context.Context, unit string) (restarts int, failed []credFailure)
	Detail(ctx context.Context, unit string) unitDetail
}

type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	json           bool
	// check has status show only what is wrong.
	check bool
	// untilBoot has stop leave what it stops to start at the next boot.
	untilBoot bool
	replace   []string
	// selector, each key=value, limits a command to the VMs with all of
	// those labels.
	selector []string
	unitDir  string
	// dataRoot is put before the paths of VMs' files; empty outside tests.
	dataRoot string
	// leaveStopped has a refresh leave stopped the VMs down or stop stopped.
	leaveStopped bool
	cacheDir     string
	// lockDir is where a project is locked against two commands changing
	// it at once; empty for no locking.
	lockDir string
	// tmpDir is where a decrypted login file is kept for the length of a
	// command: in memory.
	tmpDir string
	// policyDir holds the API's policies, one per client.
	policyDir string
	// policyOwner owns the policies: root, but for tests.
	policyOwner uint32
	authPlain   string
	// authErr is why the spec's auth_file could not be decrypted.
	authErr       error
	systemd       state
	run           image.Runner
	bin           string
	checkBin      func(path string) error
	digest        func(ctx context.Context, image, authFile string) (string, error)
	root          bool
	proc          string
	cgroup        string
	interact      func(args, environ []string, mode console.Mode) (int, error)
	journal       func(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error)
	installUpdate func(source, target, checksum string) error
	// consoleDir, if set, holds VMs' console sockets by machine name: tests.
	consoleDir string
	// netDown removes what a network's daemon may have left behind.
	netDown func(bridge, owner string) error
	// keepOnBridges puts a VM's cards back on the host's bridges.
	keepOnBridges func(ctx context.Context, cards []network.Card, every time.Duration, logf func(format string, args ...any))
	// listening, if set, returns the ports programs on this host listen on.
	listening func() ([]apply.Listener, error)
	// published, if set, waits for a network to publish its guests' ports.
	published func(ctx context.Context, project, network string, ports map[string][]string) error
	// failed, if set, is told of each action of a plan that fails.
	failed    func(id string, err error)
	onConsole func(ctx context.Context, socket, command string, out io.Writer) (int, error)
	running   bool
	// installed is for a command run without a spec: its config is only what
	// installedTargets found.
	installed      bool
	statsEvery     time.Duration
	statsRounds    int
	stdoutTerminal bool
	verbose        bool
}

func (e env) fail(err error) int {
	fmt.Fprint(e.stderr, "spawnah: ")
	e.explain(err)
	return exitError
}

// explain prints an error and, on a line of its own, what to do about it.
func (e env) explain(err error) {
	fmt.Fprintln(e.stderr, err)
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
		unitDir:       resource.UnitDir,
		cacheDir:      filepath.Join(resource.DataDir, "images"),
		lockDir:       resource.DataDir,
		tmpDir:        "/run",
		policyDir:     iapi.PolicyDir,
		systemd:       systemctl{run: runCommand},
		run:           runCommand,
		bin:           bin,
		checkBin:      rootOwned,
		digest:        lookUp,
		root:          os.Geteuid() == 0,
		proc:          "/proc",
		cgroup:        "/sys/fs/cgroup",
		interact:      interactive,
		onConsole:     runOnConsole,
		journal:       runJournal,
		installUpdate: installUpdate,
		netDown:       network.Down,
		keepOnBridges: network.KeepOnBridges,
		listening:     apply.Listening,
		published:     awaitPublished,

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
	case "config":
		return cmdConfig(e, args[1:])
	case "export":
		return cmdExport(e, args[1:])
	case "convert":
		return cmdConvert(e, args[1:])
	case "update":
		return cmdUpdate(e, args[1:])
	case "images":
		return cmdImages(e, args[1:])
	case "import":
		return cmdImport(e, args[1:])
	case "api":
		return cmdAPI(e, args[1:])
	case "completion":
		return cmdCompletion(e, args[1:])
	case "image", "rmi":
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

func startStop(name string) bool { return name == "start" || name == "stop" || name == "restart" }

// podmanImages turns podman's image commands, "image ls|list|rm|prune" and
// "rmi", into the arguments spawnah images takes.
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
			if a != "-a" && a != "--all" {
				return nil, hint.New(fmt.Sprintf("image %s: unexpected argument %q", sub, a), "spawnah image ls lists every cached disk and unpacked image; it takes nothing else")
			}
		}
		return nil, nil
	case "rm":
		return remove("image rm", rest)
	case "prune":
		// podman's plain prune removes only the images nothing is built on,
		// and asks first; with -a, every one no container uses.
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

func cmdSpec(e env, name string, args []string) int {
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
	if name == "status" {
		fs.BoolVar(&e.check, "check", false, "print only what is wrong, and exit 2 if anything is")
	}
	if name == "stop" {
		fs.BoolVar(&e.untilBoot, "until-boot", false, "leave them to start at the host's next boot")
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
		fs.Func("e", "only the VMs of this environment, as -l env=NAME", func(v string) error {
			if v == "" || strings.Contains(v, "=") {
				return fmt.Errorf("%q: want an environment's name", v)
			}
			e.selector = append(e.selector, config.EnvLabel+"="+v)
			return nil
		})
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
	fileSet := false
	fs.Visit(func(f *flag.Flag) { fileSet = fileSet || f.Name == "f" })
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
	// The VMs, containers and networks named, or cp's two sides. No command
	// that acts on all of a spec takes an argument.
	named := slices.Clone(fs.Args())
	if name == "exec" {
		named = named[:1]
	}
	// Only the spec file itself being missing: a file the spec names, such
	// as a key, can be missing too.
	var missing *os.PathError
	noSpec := errors.As(err, &missing) && missing.Path == *file && errors.Is(missing, os.ErrNotExist)
	switch {
	case !noSpec:
	case fileSet || len(named) == 0 && name != "status" && name != "ps":
		return e.fail(hint.Wrap(err, "name the spec file with -f FILE"))
	case len(e.selector) > 0:
		return e.fail(hint.New("labels and environments need a spec", "name the spec file with -f FILE, or omit -l and -e to show every installed project"))
	case len(named) == 0:
		code, err := cmdHostStatus(ctx, e, name == "ps")
		if err != nil {
			return e.fail(err)
		}
		return code
	default:
		// What is installed says which project the names are in, as ps lists
		// them.
		e.installed = true
		if name == "cp" {
			cfg, err = installedCp(e, named)
		} else {
			cfg, err = installedTargets(e, named, name == "inspect")
		}
		if err != nil {
			return e.fail(err)
		}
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
		case name != "refresh":
			// Said with whatever else is wrong with the plan, and up goes no
			// further.
			e.authErr = err
			e.digest = func(context.Context, string, string) (string, error) {
				return "", fmt.Errorf("auth_file %s could not be decrypted: %w", cfg.AuthFile, err)
			}
		default:
			// Going on would pull with a file podman cannot read, and
			// settle for whatever copy of an image the host has.
			return e.fail(authFileError(cfg.AuthFile, err))
		}
	}
	if err := e.checkSelector(cfg); err != nil {
		return e.fail(err)
	}
	target := ""
	if name != "cp" && len(named) > 0 {
		for i := range named {
			named[i] = specName(cfg, named[i])
		}
		target = named[0]
	}
	if name == "console" {
		fmt.Fprintf(e.stderr, "spawnah: console is now: spawnah exec --console %s\n", target)
		if _, ok := cfg.Containers[target]; ok {
			return e.fail(noConsole(target))
		}
		if _, ok := cfg.VMs[target]; !ok {
			return e.fail(hint.New(fmt.Sprintf("no VM %q in the spec", target), "the spec's VMs are: %s", strings.Join(vmNames(cfg), ", ")))
		}
		code, err := e.attach(cfg, target, *escape)
		if err != nil {
			return e.fail(err)
		}
		return code
	}
	if name == "logs" {
		code, err := cmdLogs(ctx, e, cfg, target, logs)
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
		if err := cmdInspect(ctx, e, cfg, named, *format); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	if name == "stats" {
		// JSON is one sample: a program asks again when it wants another.
		if err := cmdStats(ctx, e, cfg, named, !*noStream && !e.json); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	if name == "ps" {
		if err := cmdPs(ctx, e, cfg, target); err != nil {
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
		code, err := cmdExec(ctx, e, cfg, target, argv, execOpts{user: *user, mode: mode, console: *attach, escape: *escape})
		if err != nil {
			return e.fail(err)
		}
		return code
	}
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
		code, err := cmdStartStop(ctx, e, cfg, name, named)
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

// diskFormat is raw or qcow2, read from the file's own header, which refuses
// a qcow2 that reads another file or is encrypted: copied as root, that other
// file would end up in the VM's disk.
func diskFormat(ctx context.Context, run image.Runner, path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // a disk file the spec or the store names
	if err != nil {
		return "", err
	}
	format, err := image.HeaderFormat(f)
	_ = f.Close()
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return format, checkFormat(ctx, run, path, format)
}

// qemu-img is only ever told the format, never left to guess it, and is
// given no longer than these.
const (
	qemuInfoTimeout    = time.Minute
	qemuConvertTimeout = 6 * time.Hour
)

// checkFormat asks qemu-img, told the format, for what the header check may
// have missed.
func checkFormat(ctx context.Context, run image.Runner, path, format string) error {
	type info struct {
		Format    string `json:"format"`
		Backing   string `json:"backing-filename"`
		Encrypted bool   `json:"encrypted"`
		Specific  struct {
			Data struct {
				DataFile string `json:"data-file"`
			} `json:"data"`
		} `json:"format-specific"`
	}
	read := func(args ...string) (info, error) {
		var i info
		ctx, cancel := context.WithTimeout(ctx, qemuInfoTimeout)
		defer cancel()
		out, err := run(ctx, "qemu-img", append([]string{"info", "--output=json"}, args...)...)
		if err != nil {
			return i, err
		}
		if err := json.Unmarshal(out, &i); err != nil {
			return i, fmt.Errorf("qemu-img info: %w", err)
		}
		return i, nil
	}
	i, err := read("-f", format, path)
	if err != nil {
		return err
	}
	switch {
	case i.Backing != "":
		return hint.New(fmt.Sprintf("%s reads a backing file, %s", path, i.Backing),
			"flatten it into a file of its own first: qemu-img convert -O qcow2 %s FLAT.qcow2", path)
	case i.Specific.Data.DataFile != "":
		return fmt.Errorf("%s keeps its data in another file, %s; flatten it first", path, i.Specific.Data.DataFile)
	case i.Encrypted:
		return fmt.Errorf("%s is encrypted; decrypt it first", path)
	}
	return nil
}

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

// checkSelector refuses a malformed -l, or one that picks out nothing: a typo
// would otherwise look like a matching host.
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
		"labels are under vm.NAME.labels and container.NAME.labels in the spec; -e ENV is -l env=ENV, for the VMs under env.ENV")
}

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
		if v.Matches(e.selector) && slices.ContainsFunc(v.NetCards(), func(c config.Card) bool { return c.Network == name }) {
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

// resolved is the spec's resources with each image looked up, so the plan can
// tell a tag has moved. A name with a digest in it is asked about only to tell
// whether it is what an existing VM's disk was built from.
func (e env) resolved(ctx context.Context, cfg *config.Config, existing []host.Existing, kinds ...resource.Kind) (desired []resource.Resource, unchecked int) {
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
		var ref string
		switch {
		case !slices.Contains(kinds, desired[i].Kind):
		case desired[i].Kind == resource.KindVM:
			ref = desired[i].VM.Image
		case desired[i].Kind == resource.KindContainer:
			ref = desired[i].Container.Image
		}
		pin := strings.Contains(ref, "@sha256:")
		if ref == "" || pin && !slices.ContainsFunc(existing, func(x host.Existing) bool {
			return x.ID() == desired[i].ID() && plan.AsksPin(&desired[i], &x)
		}) {
			continue
		}
		digest, done := digests[ref]
		if !done {
			var err error
			switch {
			case image.IsLocal(ref) && !e.root:
				err = errors.New("only root's podman has the images spawnah builds from; run it with sudo")
			case image.IsLocal(ref):
				digest, err = image.LocalDigest(ctx, e.run, ref)
			default:
				digest, err = e.digest(ctx, ref, e.authFile(cfg))
			}
			if err != nil {
				what := ref + " has moved"
				if pin {
					what = desired[i].ID() + "'s disk was built from " + ref
				}
				fmt.Fprintf(e.stderr, "note: could not check whether %s: %v\n", what, err)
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
		TreeDir:  filepath.Join(e.cacheDir, image.TreeDir),
		CacheDir: e.cacheDir,
		Convert: func(ctx context.Context, src, format, dst string) error {
			if format == "" {
				var err error
				if format, err = diskFormat(ctx, e.run, src); err != nil {
					return err
				}
			}
			ctx, cancel := context.WithTimeout(ctx, qemuConvertTimeout)
			defer cancel()
			_, err := e.run(ctx, "qemu-img", "convert", "-q", "-f", format, "-O", "raw", src, dst)
			return err
		},
		NetDown:   e.netDown,
		IsBridge:  network.IsBridge,
		Listening: e.listening,
		Published: e.published,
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
			if err == nil || !e.root && errors.Is(err, fs.ErrPermission) {
				return err
			}
			return hint.New(err.Error(), "make the program and every directory above it root's own, and writable by nobody else")
		},
		Decrypts: func(ctx context.Context, name, path string) error {
			_, err := e.run(ctx, "systemd-creds", "decrypt", "--no-ask-password", "--name="+name, path, "/dev/null")
			return err
		},
		Unit:         unit.Options{Bin: e.bin, UnitDir: e.unitDir},
		Logf:         logf,
		Unprivileged: !e.root,
		Root:         e.dataRoot,
		LeaveStopped: e.leaveStopped,
		Failed:       e.failed,
	}
}

func cmdPlan(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	desired, unchecked := e.resolved(ctx, cfg, existing, resource.KindVM, resource.KindContainer)
	e.builtHere(cfg, existing)
	actions, held, err := e.diff(cfg, desired, existing)
	if err != nil {
		return exitError, err
	}
	problems, skipped := e.refusals(ctx, cfg, desired, existing, actions)
	_, old := unrunnable(e.vmspawnCheck(ctx, actions), actions)
	e.noteUnrecorded(desired, existing)
	e.render(actions, unchecked, held, e.leftToGuests(cfg, desired, existing, actions), append(slices.Clone(problems), old...), skipped)
	e.explainAll(problems)
	e.explainAll(old)
	if n := len(problems); n > 0 {
		return exitError, hint.New(fmt.Sprintf("up would refuse this plan on this host: %d problem(s), above", n),
			"only this host was checked, as it is now; plan a spec for another host there")
	}
	if n := len(old); n > 0 {
		return exitError, hint.New(fmt.Sprintf("%d VM(s) need a newer systemd-vmspawn than this host's", n),
			"up leaves them out and makes the rest")
	}
	if len(actions) > 0 {
		return exitChanges, nil
	}
	return exitOK, nil
}

// refusals is everything up refuses a plan for before it changes anything.
// What only root can see is skipped, and said in a note.
func (e env) refusals(ctx context.Context, cfg *config.Config, desired []resource.Resource, existing []host.Existing, actions []plan.Action) ([]apply.Problem, []apply.Skipped) {
	var problems []apply.Problem
	var skipped []apply.Skipped
	// A spec with nothing in it is far more often a wrong or half-written
	// file than a wish to remove everything, and destroy exists for that.
	if len(desired) == 0 && len(existing) > 0 {
		problems = append(problems, apply.Problem{Err: hint.New(
			fmt.Sprintf("the spec defines no resources, but project %q has %d on this host", cfg.Project, len(existing)),
			"to remove them, run: spawnah destroy")})
	}
	if e.authErr != nil {
		if e.root {
			problems = append(problems, apply.Problem{Err: authFileError(cfg.AuthFile, e.authErr)})
		} else {
			skipped = append(skipped, apply.Skipped{What: "that auth_file decrypts"})
		}
	}
	if len(actions) > 0 && e.checkBin != nil {
		if err := e.checkBin(e.bin); err != nil {
			problems = append(problems, apply.Problem{Err: err})
		}
	}
	p, s := e.applier(cfg).Check(ctx, actions)
	problems, skipped = append(problems, p...), append(skipped, s...)
	var ids []string
	unseen := map[string][]string{}
	for _, s := range skipped {
		if unseen[s.ID] == nil {
			ids = append(ids, s.ID)
		}
		unseen[s.ID] = append(unseen[s.ID], s.What)
	}
	for _, id := range ids {
		what := strings.Join(unseen[id], ", ")
		if id != "" {
			what = id + ": " + what
		}
		fmt.Fprintf(e.stderr, "note: not checked, as only root can: %s; run it with sudo\n", what)
	}
	return problems, skipped
}

func (e env) explainAll(problems []apply.Problem) {
	for _, p := range problems {
		e.explain(p)
	}
}

func authFileError(path string, err error) error {
	return hint.Wrap(fmt.Errorf("auth_file %s could not be decrypted: %w", path, err),
		"encrypt it again on this host: (umask 077; systemd-creds encrypt --tpm2-pcrs= - %s)", path)
}

// builtHere fills in the digest of a local image a unit has none recorded for,
// from the cache's note.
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

// noteUnrecorded names the VMs whose disks have no image digest on record, for
// which a moved tag cannot be seen. Only the registry's digest is recorded:
// podman's can differ, through a lagging mirror, and would read as a move.
func (e env) noteUnrecorded(desired []resource.Resource, existing []host.Existing) {
	for _, d := range desired {
		if d.Kind != resource.KindVM || d.ImageDigest == "" {
			continue
		}
		for _, x := range existing {
			// An ephemeral VM is given a new disk instead: see plan.Diff.
			// One that upgrades itself is given none for a move that is seen.
			if x.Kind == resource.KindVM && x.Name == d.Name && x.ImageDigest == "" && x.DiskHash == d.DiskHash && (d.VM == nil || !d.VM.GuestUpgrades) &&
				(d.VM == nil || !d.VM.Ephemeral || x.Hash != d.Hash || !x.Active) {
				fmt.Fprintf(e.stderr, "note: vm.%s: what its disk was built from is not on record (%s could not be looked up then), so a moved tag is not seen until the disk is next rebuilt\n", d.Name, d.VM.Image)
			}
		}
	}
}

// leftToGuests are the VMs picked out whose image has moved and that are left
// to upgrade themselves, each said in a note.
func (e env) leftToGuests(cfg *config.Config, desired []resource.Resource, existing []host.Existing, actions []plan.Action) []plan.Moved {
	left := slices.DeleteFunc(plan.LeftToGuests(desired, existing, actions), func(m plan.Moved) bool {
		return !e.picked(cfg, resource.KindVM, m.Name)
	})
	for _, m := range left {
		how := "the guest upgrades itself, or"
		if image.IsLocal(m.Image) {
			how = "the guest cannot fetch a localhost/ image;"
		}
		fmt.Fprintf(e.stderr, "note: vm.%s: %s; %s spawnah up --replace %s rebuilds its disk\n", m.Name, m, how, m.Name)
	}
	return left
}

func (e env) render(actions []plan.Action, unchecked, held int, left []plan.Moved, problems []apply.Problem, skipped []apply.Skipped) {
	if e.json {
		type action struct {
			ID        string   `json:"id"`
			Kind      string   `json:"kind"`
			Name      string   `json:"name"`
			Op        string   `json:"op"`
			Changes   []string `json:"changes,omitempty"`
			LosesData bool     `json:"loses_data"`
			ImageFrom string   `json:"image_from,omitempty"`
			ImageTo   string   `json:"image_to,omitempty"`
		}
		type moved struct {
			ID        string `json:"id"`
			Image     string `json:"image"`
			ImageFrom string `json:"image_from"`
			ImageTo   string `json:"image_to"`
		}
		type notChecked struct {
			ID   string `json:"id"`
			What string `json:"what"`
		}
		out := struct {
			Actions []action `json:"actions"`
			// Unchecked counts the images that could not be looked up: with
			// any, no actions does not mean the host matches the spec.
			Unchecked int `json:"unchecked_images"`
			HeldBack  int `json:"held_back,omitempty"`
			// Moved are images that have moved with no action for it, left
			// to the guests.
			Moved []moved `json:"moved_images,omitempty"`
			// Problems are why up would refuse the plan, or a VM of it, on
			// this host. With any checks skipped, none does not mean that up
			// would take it.
			Problems []resourceError `json:"problems"`
			Skipped  []notChecked    `json:"not_checked,omitempty"`
		}{Actions: []action{}, Unchecked: unchecked, HeldBack: held, Problems: []resourceError{}}
		for _, p := range problems {
			out.Problems = append(out.Problems, resourceError{p.ID, p.Err.Error(), hint.Of(p.Err)})
		}
		for _, s := range skipped {
			out.Skipped = append(out.Skipped, notChecked{s.ID, s.What})
		}
		for _, a := range actions {
			name := ""
			if a.Desired != nil {
				name = a.Desired.Name
			} else if a.Existing != nil {
				name = a.Existing.Name
			}
			out.Actions = append(out.Actions, action{a.ID(), kindWord(a.ID()), name, a.Op.String(), a.Changes, a.Destructive(), a.ImageFrom, a.ImageTo})
		}
		for _, m := range left {
			out.Moved = append(out.Moved, moved{"vm." + m.Name, m.Image, m.From, m.To})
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
// disks for ephemeral VMs whose image has moved.
func cmdRefresh(ctx context.Context, e env, cfg *config.Config, _ bool) (int, error) {
	e.leaveStopped = true
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	// Until the boot, one stopped for that long is as one stopped for good.
	for i, x := range existing {
		existing[i].Disabled = x.Disabled || e.stoppedUntilBoot(ctx, x)
	}
	desired, unchecked := e.resolved(ctx, cfg, existing, resource.KindVM, resource.KindContainer)
	e.builtHere(cfg, existing)
	all, _, err := e.diff(cfg, desired, existing)
	if err != nil {
		return exitError, err
	}
	var actions []plan.Action
	var failed []apply.Problem
	e.failed = func(id string, err error) { failed = append(failed, apply.Problem{ID: id, Err: err}) }
	rest := 0
	for _, a := range all {
		if refreshes(a) {
			actions = append(actions, a)
		} else {
			rest++
		}
	}
	if len(actions) > 0 {
		if e.checkBin != nil {
			if err := e.checkBin(e.bin); err != nil {
				return exitError, err
			}
		}
		plan.Render(e.stdout, actions)
		fmt.Fprintln(e.stdout)
		// The VMs' new disks first, then each container on its own: one that
		// cannot be restarted holds up neither the VMs nor the others.
		var vms []plan.Action
		var cts [][]plan.Action
		for _, a := range actions {
			if a.Op == plan.Refresh {
				vms = append(vms, a)
			} else {
				cts = append(cts, []plan.Action{a})
			}
		}
		var done []plan.Action
		for _, batch := range append([][]plan.Action{vms}, cts...) {
			if len(batch) == 0 {
				continue
			}
			before := len(failed)
			ok, err := e.applyDone(ctx, cfg, batch, e.vmspawnCheck(ctx, batch))
			done = append(done, ok...)
			var refused *apply.Refused
			switch {
			case err == nil || len(failed) > before:
			case errors.As(err, &refused):
				failed = append(failed, refused.Problems...)
			default:
				failed = append(failed, apply.Problem{Err: err})
			}
		}
		e.dropSuperseded(superseded(done))
		if len(failed) == 0 {
			fmt.Fprintln(e.stdout, "\nDone.")
		}
	}
	if rest > 0 {
		fmt.Fprintf(e.stdout, "%d other change(s) are left for spawnah up; spawnah plan shows them.\n", rest)
	}
	// Each with its hint: run from a timer, the journal is all there is to go on.
	if len(failed) == 1 {
		return exitError, failed[0]
	}
	if len(failed) > 0 {
		e.explainAll(failed)
		return exitError, fmt.Errorf("the refresh was not done in full: %d problem(s), above", len(failed))
	}
	// A refresh that could not look images up has failed, or a timer would
	// report success for ever.
	if unchecked > 0 {
		return exitError, hint.New(fmt.Sprintf("%d image(s) could not be looked up, so their VMs and containers were not checked", unchecked),
			"the notes above say why")
	}
	if len(actions) == 0 {
		fmt.Fprintln(e.stdout, "No ephemeral VM's or running container's image has moved.")
	}
	return exitOK, nil
}

// refreshes reports whether a refresh does a, leaving the rest to up: a new
// disk for an ephemeral VM, or the restart of a running container whose image
// is all that moved. One that is stopped stays so. A container started by hand
// is never enabled, so only one kept down by down reads as disabled.
func refreshes(a plan.Action) bool {
	if a.Op == plan.Refresh {
		// Its unit is written again, which would publish the spec's ports.
		return a.Existing == nil || !a.Desired.PortsDiffer(a.Existing.Spec)
	}
	manual := a.Desired != nil && a.Desired.Container != nil && a.Desired.Container.Manual
	return a.ImageOnly && a.Existing.Active && (manual || !a.Existing.Disabled)
}

func cmdUp(ctx context.Context, e env, cfg *config.Config, yes bool) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	desired, unchecked := e.resolved(ctx, cfg, existing, resource.KindVM, resource.KindContainer)
	e.builtHere(cfg, existing)
	actions, held, err := e.diff(cfg, desired, existing)
	if err != nil {
		return exitError, err
	}
	problems, skipped := e.refusals(ctx, cfg, desired, existing, actions)
	e.noteUnrecorded(desired, existing)
	e.render(actions, unchecked, held, e.leftToGuests(cfg, desired, existing, actions), problems, skipped)
	// Said before the question, and not asked about: up refuses them.
	check := e.vmspawnCheck(ctx, actions)
	runnable, old := unrunnable(check, actions)
	if len(problems) == 1 && len(old) == 0 {
		return exitError, &apply.Refused{Problems: problems}
	}
	e.explainAll(problems)
	e.explainAll(old)
	if len(problems) > 0 {
		return exitError, hint.New(fmt.Sprintf("up refuses this plan: %d problem(s), above; nothing was changed", len(problems)),
			"put them right and run it again")
	}
	if len(actions) == 0 {
		return exitOK, nil
	}
	if !confirm(e, runnable, yes) {
		return exitError, errNotConfirmed
	}
	fmt.Fprintln(e.stdout)
	done, err := e.applyDone(ctx, cfg, actions, check)
	e.dropSuperseded(superseded(done))
	if err != nil {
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
	a := e.applier(cfg)
	// Data disks whose VMs are gone go with the project, and are said and
	// asked about as a VM's are.
	var left []string
	if len(e.selector) == 0 {
		if left, err = leftDataDisks(a, cfg.Project, actions); err != nil {
			return exitError, err
		}
	}
	plan.RenderLeft(e.stdout, actions, left)
	if len(actions) > 0 || len(left) > 0 {
		if !confirm(e, actions, yes, left...) {
			return exitError, errNotConfirmed
		}
		fmt.Fprintln(e.stdout)
	}
	if err := a.Apply(ctx, actions); err != nil {
		return exitError, err
	}
	// The images its containers ran from go with them, if nothing else runs
	// from them; its VMs' disks are kept for the next VM like them.
	e.dropSuperseded(superseded(actions))
	if len(e.selector) > 0 {
		return exitOK, nil
	}
	return exitOK, a.CleanProject(cfg.Project, left)
}

// leftDataDisks returns the project's data disks that no VM the actions
// delete takes with it: those of VMs that are gone.
func leftDataDisks(a *apply.Applier, project string, actions []plan.Action) ([]string, error) {
	volumes, err := a.DataVolumes(project)
	if err != nil {
		return nil, err
	}
	going := map[string]bool{}
	for _, act := range actions {
		if act.Op == plan.Delete && act.Kind() == resource.KindVM {
			going[resource.DataPath(project, act.Existing.Name)] = true
		}
	}
	var left []string
	for _, v := range volumes {
		if !going[v] {
			left = append(left, v)
		}
	}
	return left, nil
}

var errNotConfirmed = hint.New("nothing was changed: this plan destroys data and was not confirmed",
	"answer \"yes\" at the question, or pass -y to skip it")

// confirm asks before a plan that loses data goes ahead. volumes are data
// disks lost besides the plan's.
func confirm(e env, actions []plan.Action, yes bool, volumes ...string) bool {
	var losing []string
	diskless := 0
	for _, a := range actions {
		if a.Destructive() {
			losing = append(losing, a.ID())
			if a.Diskless() {
				diskless++
			}
		}
	}
	if len(losing) == 0 && len(volumes) == 0 {
		return true
	}
	// How many, and which, is said either way: a spec that lost most of its
	// VMs to a bad edit makes a plan that looks like any other.
	var parts []string
	if len(losing) > 0 {
		what := fmt.Sprintf("the disks of %d VMs", len(losing))
		switch {
		case diskless == len(losing) && len(losing) == 1:
			what = "the TPM state and firmware variables of 1 VM"
		case diskless == len(losing):
			what = fmt.Sprintf("the TPM state and firmware variables of %d VMs", len(losing))
		case len(losing) == 1:
			what = "the disk of 1 VM"
		}
		parts = append(parts, what+" ("+strings.Join(losing, ", ")+")")
	}
	switch len(volumes) {
	case 0:
	case 1:
		parts = append(parts, "1 data disk left by a VM that is gone ("+volumes[0]+")")
	default:
		parts = append(parts, fmt.Sprintf("%d data disks left by VMs that are gone (%s)", len(volumes), strings.Join(volumes, ", ")))
	}
	what := strings.Join(parts, " and ")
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
	if e.check {
		installed, err := host.Discover(e.unitDir, cfg.Project)
		if err != nil {
			return exitError, err
		}
		return e.checkStatus(ctx, cfg.Project, rows, installed)
	}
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
		restarts, addr := "-", statusAddress(row)
		if row.Restarts != nil {
			restarts = strconv.Itoa(*row.Restarts)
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
	e.noteUnread(rows)
	return exitOK, nil
}

func (e env) statusRows(ctx context.Context, cfg *config.Config) []statusRow {
	rows := []statusRow{}
	// A running VM has the MAC its unit was installed with, which is not
	// the spec's if that was edited since.
	macs := map[string]string{}
	installed := map[string]host.Existing{}
	if existing, err := host.Discover(e.unitDir, cfg.Project); err == nil {
		for _, x := range existing {
			installed[x.ID()] = x
			if vm, ok := recordedGuest(x); ok && x.Kind == resource.KindVM {
				macs[x.Name] = vm.MAC
			}
		}
	}
	for _, r := range resource.FromConfig(cfg) {
		if !e.picked(cfg, r.Kind, r.Name) || e.running && r.Kind == resource.KindNetwork {
			continue
		}
		st := "absent"
		row := statusRow{ID: r.ID(), Kind: kindWord(r.ID()), Name: r.Name}
		path := unit.Path(r.Project, r.Kind, r.Name, unit.Options{UnitDir: e.unitDir})
		if _, err := os.Stat(path); err == nil {
			st = e.systemd.State(ctx, r.UnitName())
			row.State = st
			n, failed := e.systemd.Health(ctx, r.UnitName())
			if n >= 0 {
				row.Restarts = &n
			}
			x, ok := installed[r.ID()]
			if !ok {
				x = host.Existing{Project: r.Project, Kind: r.Kind, Name: r.Name, UnitPath: path, Spec: r.SpecJSON()}
			}
			e.unitNotes(&row, x, failed)
		}
		if e.running && st != "active" {
			continue
		}
		row.State = st
		switch {
		case r.Kind == resource.KindNetwork:
			row.Bridge = r.Network.Bridge
			if r.Network.Subnet.IsValid() {
				row.Subnet = r.Network.Subnet.String()
			}
		case r.Kind == resource.KindContainer && len(r.Container.NICs) == 0:
			if hl := r.Container.HostLink; hl != nil {
				row.Address, _, _ = strings.Cut(hl.Address, "/")
			}
		case r.Kind == resource.KindContainer:
			nic := r.Container.NICs[0]
			row.MAC = nic.MAC
			if st == "active" && cfg.Networks[nic.Network].Mode != config.ModeSwitch {
				e.leasedAddress(&row, r.Project, nic.Network, nic.MAC)
			}
		default:
			// The first card on a network of the spec's that gives out
			// addresses is the one with an address spawnah knows; a switch
			// gives none to wait for.
			type card struct{ network, mac string }
			var cards []card
			if r.VM.Network != "" && st == "active" {
				cards = append(cards, card{r.VM.Network, macs[r.Name]})
			}
			for _, n := range r.VM.NICs {
				if n.Network != "" {
					cards = append(cards, card{n.Network, n.MAC})
				}
			}
			if r.VM.HostBridge != "" {
				row.MAC = r.VM.MAC
			}
			i := slices.IndexFunc(cards, func(c card) bool { return cfg.Networks[c.network].Mode != config.ModeSwitch })
			switch {
			case i >= 0:
				row.MAC = cards[i].mac
				if st == "active" {
					row.awaited = e.leasedAddress(&row, r.Project, cards[i].network, cards[i].mac)
				}
			case len(cards) > 0:
				row.MAC = cards[0].mac
			}
		}
		rows = append(rows, row)
	}
	return rows
}

type statusRow struct {
	Project  string   `json:"project,omitempty"`
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Restarts *int     `json:"restarts,omitempty"`
	Address  string   `json:"address,omitempty"`
	MAC      string   `json:"mac,omitempty"`
	Subnet   string   `json:"subnet,omitempty"`
	Bridge   string   `json:"bridge,omitempty"`
	Notes    []string `json:"notes,omitempty"`
	// Unread is what was left out for not being this user's to read:
	// "address" or "trouble".
	Unread  []string `json:"unread,omitempty"`
	awaited bool
	// unit is what is installed, and bad whether Notes say that something is
	// wrong with it.
	unit host.Existing
	bad  bool
}

func kindWord(id string) string {
	kind, _, _ := strings.Cut(id, ".")
	return kind
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// changedByOthers is the first component of path, itself included, that is
// missing, not root's, or writable by someone else. An empty string means
// the whole path is root's alone.
func changedByOthers(path string) (string, error) {
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Stat(p) //nolint:gosec // validating each component of this operator-supplied path is the job
		if err != nil {
			return "", err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return p, nil
		}
		if p == filepath.Dir(p) {
			return "", nil
		}
	}
}

// rootOwned refuses a spawnah binary that someone other than root could
// replace: the units run it as root at every start.
func rootOwned(bin string) error {
	p, err := changedByOthers(bin)
	if err != nil || p == "" {
		return err
	}
	return hint.New(
		fmt.Sprintf("the units would run %s as root, and a user other than root can change %s", bin, p),
		"install spawnah where only root can write, such as /usr/local/bin, and run that copy")
}

// programOnlyRoot is the same check for a credential command, as written and
// as its links resolve. up makes it once; each start makes it again.
func programOnlyRoot(path string) error {
	check := func(p string) error {
		bad, err := changedByOthers(p)
		if err != nil || bad == "" {
			return err
		}
		return fmt.Errorf("a user other than root can change %s", bad)
	}
	if err := check(path); err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real == path {
		return err
	}
	return check(real)
}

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

// leasedAddress fills in the address a network has leased to a card, and
// reports whether there is none yet.
func (e env) leasedAddress(row *statusRow, project, netName, mac string) bool {
	path := filepath.Join(e.dataRoot, resource.LeaseFile(project, netName))
	leases, err := network.ReadLeases(path)
	if err != nil && unreadable(path) {
		row.Unread = append(row.Unread, unreadAddress)
		return false
	}
	for _, l := range leases {
		if l.MAC == mac {
			row.Address = l.IP.String()
			return false
		}
	}
	return true
}

// lockProject keeps two commands from each acting on a plan the other made stale.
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
func (e env) applyLocked(ctx context.Context, cfg *config.Config, actions []plan.Action, check func(*resource.VM) error) error {
	if e.cacheDir != "" {
		unlock, err := image.Lock(e.cacheDir, false)
		if err != nil {
			return err
		}
		defer unlock()
	}
	a := e.applier(cfg)
	a.VMSpawn = check
	return a.Apply(ctx, actions)
}

// applyDone applies a plan as applyLocked does, and returns with its error
// the actions that did not fail. A plan refused before anything was done has
// none.
func (e env) applyDone(ctx context.Context, cfg *config.Config, actions []plan.Action, check func(*resource.VM) error) ([]plan.Action, error) {
	var failed []string
	told := e.failed
	e.failed = func(id string, err error) {
		failed = append(failed, id)
		if told != nil {
			told(id, err)
		}
	}
	err := e.applyLocked(ctx, cfg, actions, check)
	if err == nil {
		return actions, nil
	}
	if len(failed) == 0 {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(actions), func(a plan.Action) bool { return slices.Contains(failed, a.ID()) }), err
}

// vmspawnCheck refuses each VM's unit where this host's systemd-vmspawn is
// too old. It is nil when no action writes a VM's unit, vmspawn could not be
// asked, or it is new enough.
func (e env) vmspawnCheck(ctx context.Context, actions []plan.Action) func(*resource.VM) error {
	if e.run == nil || !slices.ContainsFunc(actions, apply.WritesVMUnit) {
		return nil
	}
	v, err := vmspawn.Version(ctx, e.run)
	if err != nil {
		fmt.Fprintln(e.stderr, "note: could not read systemd-vmspawn's version; VMs were not checked")
		return nil
	}
	if err := vmspawn.Check(v); err != nil {
		return func(*resource.VM) error { return err }
	}
	return nil
}

// unrunnable returns the plan without the VMs that this host cannot run, and
// why it cannot run each.
func unrunnable(check func(*resource.VM) error, actions []plan.Action) (rest []plan.Action, old []apply.Problem) {
	if check == nil {
		return actions, nil
	}
	for _, act := range actions {
		if apply.WritesVMUnit(act) {
			if err := check(act.Desired.VM); err != nil {
				old = append(old, apply.Problem{ID: act.ID(), Err: err})
				continue
			}
		}
		rest = append(rest, act)
	}
	return rest, old
}

func (e env) authFile(cfg *config.Config) string {
	if e.authPlain != "" {
		return e.authPlain
	}
	return cfg.AuthFile
}

// decryptAuthFile decrypts a login file into memory, readable by root only, and
// returns its path and a cleanup.
func (e env) decryptAuthFile(ctx context.Context, path string) (plain string, cleanup func(), err error) {
	if e.run == nil || e.tmpDir == "" {
		return "", nil, errors.New("nothing to decrypt it with")
	}
	sweepAuthFiles(e.tmpDir)
	data, err := e.run(ctx, "systemd-creds", "decrypt", "--no-ask-password", "--name=", path, "-")
	if err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(e.tmpDir, fmt.Sprintf("spawnah-auth-pid-%d-", os.Getpid()))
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

// sweepAuthFiles removes a decrypted login left behind by a spawnah that is
// gone. One whose process is still running is left, and so is a file from an
// older spawnah, which has no process in its name, until it is an hour old.
func sweepAuthFiles(dir string) {
	stale, _ := filepath.Glob(filepath.Join(dir, "spawnah-auth-*"))
	for _, old := range stale {
		if authFileInUse(old) {
			continue
		}
		_ = os.Remove(old)
	}
}

func authFileInUse(path string) bool {
	rest, ok := strings.CutPrefix(filepath.Base(path), "spawnah-auth-pid-")
	if !ok {
		info, err := os.Stat(path)
		return err == nil && time.Since(info.ModTime()) <= time.Hour
	}
	pidText, _, _ := strings.Cut(rest, "-")
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		return false
	}
	err = syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
