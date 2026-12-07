// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const logsUsage = "usage: spawnah logs [-f FILE] [--follow] [-n LINES] [--since TIME] [-t] NAME"

// logsOpts are logs' flags, as podman logs has them.
type logsOpts struct {
	follow     bool
	tail       string
	since      string
	timestamps bool
}

// cmdLogs prints what a container's program, or a VM, has written, as
// podman logs does: from the journal, where systemd keeps the output of the
// unit it runs in. A container's is its program's output; a VM's is
// systemd-vmspawn's, and its console's with log_console = true.
func cmdLogs(e env, cfg *config.Config, name string, o logsOpts) (int, error) {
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
	if o.tail != "" {
		n, err := strconv.Atoi(o.tail)
		if err != nil || n < 0 {
			return exitError, hint.New(fmt.Sprintf("-n %s: not a number of lines", o.tail), logsUsage)
		}
		args = append(args, "--lines="+strconv.Itoa(n))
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
	return e.interact(args, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}, console.Pipes)
}
