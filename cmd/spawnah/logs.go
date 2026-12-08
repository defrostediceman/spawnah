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

type logsOpts struct {
	follow     bool
	tail       string
	tailSet    bool
	since      string
	timestamps bool
}

func (o *logsOpts) setTail(v string) error {
	o.tail, o.tailSet = v, true
	return nil
}

// cmdLogs prints what a container or VM has written, from its unit's journal,
// as podman logs does.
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
		// "today".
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

// runJournal runs journalctl with no stdin, so it neither eats a script's input
// nor stops on a background terminal read.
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
