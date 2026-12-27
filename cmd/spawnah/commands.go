// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
)

// cliFlag is a flag as a shell completes it. arg is empty for a flag that
// takes no value, "FILE" for one that takes a path, or what the value is.
type cliFlag struct {
	name, arg, about string
	// help is what the command's own -h says of it, where that is not about.
	help string
	// into is what cmdSpec has the flag set: a *bool, a *string, which holds
	// its default, or a func(string) error. A command with no run parses its
	// own.
	into func(e *env) any
}

// cliCommand is a command as the shells and the manual page know it and, if it
// acts on a spec, as cmdSpec runs it.
type cliCommand struct {
	name, about string
	flags       []cliFlag
	// subs are the words the command takes first, such as images' prune.
	subs []string
	// files is true when the command's arguments are paths.
	files bool

	// run is set for the commands that act on a spec; what follows is for
	// those alone.
	run func(ctx context.Context, e env, cfg *config.Config) (int, error)
	// min and max are how many arguments it takes. Given fewer or more, it
	// says what it takes, or which argument is one too many, and its usage. One
	// with a min must have takes and usage.
	min, max     int
	takes, usage string
	// root is true for a command only root may run, and rootNamed for one only
	// root may run on what it names.
	root, rootNamed bool
	// noSpec is what it does with no spec and no names, if it can do without.
	noSpec func(ctx context.Context, e env) (int, error)
	// login is true if it reads images with the spec's auth_file.
	login bool
	// lock is true if no other command may change the project meanwhile.
	lock bool
}

const anyNumber = math.MaxInt

// options are what a command line gives a command that acts on a spec, besides
// the few that more of env's methods read.
type options struct {
	file     string
	yes      bool
	format   string
	noStream bool
	logs     logsOpts
	exec     execOpts
	// terminal and pipes are exec's -t and -i.
	terminal, pipes bool
	// args are the arguments as given, and names the VMs, containers and
	// networks among them as the spec names them.
	args, names []string
}

var (
	flagSpec    = cliFlag{name: "-f", arg: "FILE", about: "spec file", into: func(e *env) any { return &e.file }}
	flagVerbose = cliFlag{name: "-v", about: "show the output of a command that failed", into: func(e *env) any { return &e.verbose }}
	flagLabel   = cliFlag{name: "-l", arg: "KEY=VALUE", about: "only the VMs with this label",
		help: "only the VMs with this label, as key=value; may be given more than once",
		into: func(e *env) any { return (*names)(&e.selector).Set }}
	flagEnv = cliFlag{name: "-e", arg: "ENV", about: "only the VMs of this environment",
		help: "only the VMs of this environment, as -l env=NAME",
		into: func(e *env) any { return e.selectEnv }}
	flagJSON    = cliFlag{name: "--json", about: "print JSON, for a program to read", into: func(e *env) any { return &e.json }}
	flagYes     = cliFlag{name: "-y", about: "do not ask before destroying data", into: func(e *env) any { return &e.yes }}
	flagReplace = cliFlag{name: "--replace", arg: "VM", about: "build the VM's disk again, losing what is on it",
		help: "a VM whose disk is built again, losing what is on it; may be given more than once",
		into: func(e *env) any { return (*names)(&e.replace).Set }}
)

func specFlags(more ...cliFlag) []cliFlag {
	return append([]cliFlag{flagSpec, flagVerbose}, more...)
}

var cliCommands = []cliCommand{
	{name: "plan", about: "show what would change",
		flags: specFlags(flagLabel, flagEnv, flagJSON, flagReplace),
		login: true,
		run:   cmdPlan},
	{name: "up", about: "make this host match the spec",
		flags: specFlags(flagLabel, flagEnv, flagReplace, flagYes),
		root:  true, login: true, lock: true,
		run: cmdUp},
	// refresh never asks; it takes -y so that a command line made for up
	// serves for it.
	{name: "refresh", about: "ephemeral VMs & running containers onto images that have moved",
		flags: specFlags(flagLabel, flagEnv, flagYes),
		root:  true, login: true, lock: true,
		run: cmdRefresh},
	{name: "down", about: "stop everything, keeping disks",
		flags: specFlags(flagLabel, flagEnv),
		root:  true, lock: true,
		run: cmdDown},
	{name: "destroy", about: "remove everything, disks included",
		flags: specFlags(flagLabel, flagEnv, flagYes),
		root:  true, lock: true,
		run: cmdDestroy},
	startStopCommand("start", "start the VMs and containers named"),
	startStopCommand("stop", "stop the VMs and containers named",
		cliFlag{name: "--until-boot", about: "leave them to start at the host's next boot", into: func(e *env) any { return &e.untilBoot }}),
	startStopCommand("restart", "restart the VMs and containers named"),
	{name: "status", about: "installed resources, their state and addresses; -f scopes to a spec",
		flags: specFlags(flagLabel, flagEnv, flagJSON,
			cliFlag{name: "--check", about: "print only what is wrong, and exit 2 if anything is", into: func(e *env) any { return &e.check }}),
		noSpec: func(ctx context.Context, e env) (int, error) { return cmdHostStatus(ctx, e, false) },
		run:    cmdStatus},
	{name: "ps", about: "installed VMs and containers that are up, or one's processes",
		flags: specFlags(flagLabel, flagEnv, flagJSON),
		max:   1, usage: psUsage, rootNamed: true,
		noSpec: func(ctx context.Context, e env) (int, error) { return cmdHostStatus(ctx, e, true) },
		run:    runPs},
	{name: "top", about: "the processes running in a VM or container",
		flags: specFlags(flagLabel, flagEnv, flagJSON),
		min:   1, max: 1, takes: "one VM or container name", usage: topUsage, root: true,
		run: runPs},
	{name: "cp", about: "copy between the host and a running container",
		flags: specFlags(), files: true,
		min: 2, max: 2, takes: "where from and where to", usage: cpUsage, root: true,
		run: func(ctx context.Context, e env, cfg *config.Config) (int, error) {
			return exitOK, cmdCp(ctx, e, cfg, e.args[0], e.args[1])
		}},
	{name: "config", about: "the spec as spawnah reads it, templates filled in", flags: []cliFlag{flagSpec}},
	{name: "export", about: "the spec as plain systemd files, for a host without spawnah", flags: []cliFlag{flagSpec, flagLabel, flagEnv,
		{name: "-o", arg: "DIR", about: "write the files under this directory"},
		{name: "--arch", arg: "ARCH", about: "the architecture of the host they are for, amd64 or arm64"},
		{name: "--base-dir", arg: "DIR", about: "where relative paths in the spec start on the host they are for"}}},
	{name: "convert", about: "podman kube YAML as a spawnah spec", files: true, flags: []cliFlag{
		{name: "--project", arg: "NAME", about: "the spec's project, in place of the first pod's name"}}},
	{name: "inspect", about: "all spawnah knows of what is named, as JSON",
		flags: specFlags(
			cliFlag{name: "--format", arg: "TEMPLATE", about: "print each through this Go template",
				help: "print each through this Go template, such as '{{.state}}'", into: func(e *env) any { return &e.format }}),
		min: 1, max: anyNumber, takes: "the VMs, containers or networks to show", usage: inspectUsage,
		run: func(ctx context.Context, e env, cfg *config.Config) (int, error) {
			return exitOK, cmdInspect(ctx, e, cfg, e.names, e.format)
		}},
	{name: "stats", about: "processor, memory and disk use",
		flags: specFlags(flagLabel, flagEnv, flagJSON,
			cliFlag{name: "--no-stream", about: "show the figures once",
				help: "show the figures once, not refreshed until interrupted", into: func(e *env) any { return &e.noStream }}),
		max: anyNumber,
		run: func(ctx context.Context, e env, cfg *config.Config) (int, error) {
			// JSON is one sample: a program asks again when it wants another.
			return exitOK, cmdStats(ctx, e, cfg, e.names, !e.noStream && !e.json)
		}},
	{name: "exec", about: "run a command, or a shell, in a VM or container",
		flags: specFlags(
			cliFlag{name: "-u", arg: "USER", about: "who to run as in a container",
				help: "who to run as in the container: root, or a user number; default the program's user", into: func(e *env) any { return &e.exec.user }},
			cliFlag{name: "-i", about: "pipes, even on a terminal",
				help: "pipes, even on a terminal, unless -t is given too", into: func(e *env) any { return &e.pipes }},
			cliFlag{name: "-t", about: "a terminal, even when this is not one", into: func(e *env) any { return &e.terminal }},
			cliFlag{name: "--console", about: "attach to a VM's console",
				help: "attach to a VM's console, whatever its guest answers", into: func(e *env) any { return &e.exec.console }},
			cliFlag{name: "--escape", arg: "KEY", about: "the key that detaches from the console, as ^A",
				help: "the key that detaches from a VM's console, as ^A or ^]", into: func(e *env) any { return &e.exec.escape }}),
		min: 1, max: anyNumber, takes: "a VM or container name", usage: execUsage, root: true,
		run: runExec},
	// logs is the journal's to allow: root, or a member of systemd-journal
	// or wheel.
	{name: "logs", about: "what a container's program, or a VM, has printed",
		flags: specFlags(
			cliFlag{name: "--follow", about: "go on printing what comes", into: func(e *env) any { return &e.logs.follow }},
			cliFlag{name: "-F", about: "the same as --follow", into: func(e *env) any { return &e.logs.follow }},
			cliFlag{name: "-n", arg: "LINES", about: "only the last this many lines, or all", into: func(e *env) any { return e.logs.setTail }},
			cliFlag{name: "--tail", arg: "LINES", about: "the same as -n", into: func(e *env) any { return e.logs.setTail }},
			cliFlag{name: "--since", arg: "TIME", about: "only what came since this time",
				help: `only what came since this time, as journalctl takes it: "-1h", "today", "2026-12-07 10:00"`, into: func(e *env) any { return &e.logs.since }},
			cliFlag{name: "-t", about: "show when each line came", into: func(e *env) any { return &e.logs.timestamps }},
			cliFlag{name: "--timestamps", about: "the same as -t", into: func(e *env) any { return &e.logs.timestamps }}),
		min: 1, max: 1, takes: "one VM or container name", usage: logsUsage,
		run: func(ctx context.Context, e env, cfg *config.Config) (int, error) {
			return cmdLogs(ctx, e, cfg, e.names[0], e.logs)
		}},
	{name: "images", about: "the cached disks, unpacked images and imports", subs: []string{"prune", "rm"}},
	{name: "import", about: "take a disk file in, for a VM's disk_import", files: true, flags: []cliFlag{
		{name: "--digest", arg: "sha256:HEX", about: "the file's sha256, which must match"},
		{name: "--size", arg: "BYTES", about: "the file's size, which must match"},
		{name: "--json", about: "print JSON"}}},
	{name: "api", about: "turn the local Varlink API on or off", subs: []string{"enable", "disable"}},
	{name: "check", about: "check that this host has what spawnah needs"},
	{name: "completion", about: "print a shell's completion script", subs: []string{"bash", "zsh", "fish"}},
	{name: "version", about: "print the version"},
	{name: "help", about: "list the commands"},
}

func startStopCommand(verb, about string, more ...cliFlag) cliCommand {
	return cliCommand{name: verb, about: about, flags: specFlags(more...),
		min: 1, max: anyNumber, takes: "the VMs and containers to " + verb,
		usage: "usage: spawnah " + verb + " [-f FILE] NAME...; spawnah up or down for all of them",
		root:  true, lock: true,
		run: func(ctx context.Context, e env, cfg *config.Config) (int, error) {
			return cmdStartStop(ctx, e, cfg, verb, e.names)
		}}
}

func runPs(ctx context.Context, e env, cfg *config.Config) (int, error) {
	name := ""
	if len(e.names) > 0 {
		name = e.names[0]
	}
	return exitOK, cmdPs(ctx, e, cfg, name)
}

func runExec(ctx context.Context, e env, cfg *config.Config) (int, error) {
	argv := e.args[1:]
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	switch {
	case e.terminal:
		e.exec.mode = console.Terminal
	case e.pipes:
		e.exec.mode = console.Pipes
	}
	return cmdExec(ctx, e, cfg, e.names[0], argv, e.exec)
}

// flagSet is the command's flags, to be parsed into e.
func (c cliCommand) flagSet(e *env) *flag.FlagSet {
	fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	for _, f := range c.flags {
		name, help := strings.TrimLeft(f.name, "-"), f.help
		if help == "" {
			help = f.about
		}
		switch v := f.into(e).(type) {
		case *bool:
			fs.BoolVar(v, name, false, help)
		case *string:
			fs.StringVar(v, name, *v, help)
		case func(string) error:
			fs.Func(name, help, v)
		}
	}
	return fs
}

func (c cliCommand) checkArgs(args []string) error {
	switch {
	case len(args) >= c.min && len(args) <= c.max:
		return nil
	case c.takes != "":
		return hint.New(c.name+" takes "+c.takes, "%s", c.usage)
	case c.usage != "":
		return hint.New(fmt.Sprintf("%s: unexpected argument %q", c.name, args[c.max]), "%s", c.usage)
	}
	return hint.New(fmt.Sprintf("%s: unexpected argument %q", c.name, args[c.max]), "flags go before any other argument")
}
