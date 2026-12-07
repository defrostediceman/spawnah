// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const logsUsage = "usage: spawnah logs [-f FILE] [--follow] [-n LINES] [--since TIME] [-t] NAME"

// logsOpts are logs' flags, as podman logs has them.
type logsOpts struct {
	follow bool
	// tail is -n's, if tailSet: a number of lines, or all.
	tail       string
	tailSet    bool
	since      string
	timestamps bool
}

// setTail is -n's and --tail's flag.Func.
func (o *logsOpts) setTail(v string) error {
	o.tail, o.tailSet = v, true
	return nil
}

// cmdLogs prints what a container's program, or a VM, has written, as
// podman logs does: from the journal, where systemd keeps the output of the
// unit it runs in. A container's is its program's output; a VM's is
// systemd-vmspawn's, and its console's with log_console = true.
func cmdLogs(ctx context.Context, e env, cfg *config.Config, name string, o logsOpts) (int, error) {
	kind := resource.KindContainer
	_, isCT := cfg.Containers[name]
	vm, isVM := cfg.VMs[name]
	switch {
	case isCT:
	case isVM:
		kind = resource.KindVM
	default:
		return exitError, hint.New(fmt.Sprintf("no VM or container %q in the spec", name), "the spec's containers are: %s; its VMs: %s",
			containerNames(cfg), strings.Join(vmNames(cfg), ", "))
	}
	args := []string{"journalctl", "--unit=" + resource.UnitName(cfg.Project, kind, name), "--no-pager", "--output=cat"}
	if o.timestamps {
		args[3] = "--output=short-iso"
	}
	switch {
	case o.tailSet && (o.tail == "all" || o.tail == "-1"):
		// podman's word for all of it, and its number.
		args = append(args, "--lines=all")
	case o.tailSet:
		n, err := strconv.Atoi(o.tail)
		if err != nil || n < 0 {
			return exitError, hint.New(fmt.Sprintf("-n %q: not a number of lines", o.tail), "give a number, or all; %s", logsUsage)
		}
		args = append(args, "--lines="+strconv.Itoa(n))
	case o.follow:
		// Following, journalctl starts at the last ten lines; podman at
		// the first.
		args = append(args, "--lines=all")
	}
	if o.since != "" {
		// journalctl's own words for a time: "2026-12-07 10:00", "-1h",
		// "today". As one argument, it can be nothing else.
		args = append(args, "--since="+o.since)
	}
	if o.follow {
		args = append(args, "--follow")
	}
	if isVM && !vm.LogConsole {
		fmt.Fprintf(e.stderr, "spawnah: %s's console is not kept in the journal; log_console = true keeps it\n", name)
	}
	return e.journal(ctx, args, e.stdout, e.stderr)
}

// runJournal runs journalctl with no input, so that it neither takes input
// meant for what comes after it nor is stopped for reading the terminal in
// the background. It is in this process's group, so that Ctrl-C at the
// terminal reaches it as it does this; it is stopped if this is told to.
func runJournal(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // journalctl, with arguments made in cmdLogs
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		if exit.ExitCode() < 0 {
			return 128 + 2, nil // stopped, by Ctrl-C or the like
		}
		return exit.ExitCode(), nil
	case errors.Is(err, exec.ErrNotFound):
		return exitError, hint.Wrap(err, "journalctl comes with systemd")
	}
	return exitOK, err
}
