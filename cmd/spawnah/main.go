// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Command spawnah makes a host's virtual machines and networks match a
// declarative TOML spec.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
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
  version   Print the version

Flags:
  -f FILE   Spec file (default "spawnah.toml")
`

type env struct {
	stdout, stderr io.Writer
	// unitDir is where spawnah's systemd units live.
	unitDir string
}

func main() {
	e := env{stdout: os.Stdout, stderr: os.Stderr, unitDir: resource.UnitDir}
	os.Exit(run(e, os.Args[1:]))
}

func run(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, usage)
		return exitError
	}
	switch args[0] {
	case "plan":
		return cmdPlan(e, args[1:])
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

func cmdPlan(e env, args []string) int {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "spawnah plan: unexpected argument %q\n", fs.Arg(0))
		return exitError
	}

	actions, err := diff(e, *file)
	if err != nil {
		fmt.Fprintf(e.stderr, "spawnah: %v\n", err)
		return exitError
	}
	plan.Render(e.stdout, actions)
	if len(actions) > 0 {
		return exitChanges
	}
	return exitOK
}

// diff loads the spec and compares it with what is on the host.
func diff(e env, file string) ([]plan.Action, error) {
	cfg, err := config.Load(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	existing, err := host.Discover(e.unitDir, cfg.Project)
	if err != nil {
		return nil, err
	}
	return plan.Diff(resource.FromConfig(cfg), existing), nil
}
