// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/defrostediceman/spawnah/internal/image"
)

// commandError is a host command that failed. What the command itself
// printed is kept apart from the message: it is shown only with -v.
type commandError struct {
	name   string
	action string
	err    error
	output string
}

func (c *commandError) Error() string { return fmt.Sprintf("%s %s: %v", c.name, c.action, c.err) }
func (c *commandError) Unwrap() error { return c.err }

// runCommand runs a host command and returns its standard output.
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	// Only systemctl, podman and systemd-vmspawn are run; arguments come from
	// a validated spec or are fixed.
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // see above
	// Interrupted, a command is asked to stop before it is killed: podman
	// passes the request on to the container building a disk, which would
	// otherwise carry on after spawnah had gone.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 30 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, &commandError{name: name, action: args[0], err: err, output: strings.TrimSpace(stderr.String())}
	}
	return out, nil
}

// systemctl drives systemd through its command line tool.
type systemctl struct {
	run image.Runner
}

func (s systemctl) do(ctx context.Context, args ...string) error {
	_, err := s.run(ctx, "systemctl", args...)
	return err
}

func (s systemctl) DaemonReload(ctx context.Context) error { return s.do(ctx, "daemon-reload") }

func (s systemctl) Enable(ctx context.Context, unit string) error {
	return s.do(ctx, "enable", "--quiet", unit)
}

func (s systemctl) Disable(ctx context.Context, unit string) error {
	return s.do(ctx, "disable", "--quiet", unit)
}

func (s systemctl) Start(ctx context.Context, unit string) error   { return s.do(ctx, "start", unit) }
func (s systemctl) Restart(ctx context.Context, unit string) error { return s.do(ctx, "restart", unit) }
func (s systemctl) Stop(ctx context.Context, unit string) error    { return s.do(ctx, "stop", unit) }

func (s systemctl) State(ctx context.Context, unit string) string {
	// is-active exits non-zero for anything but "active" and still prints the state.
	out, _ := s.run(ctx, "systemctl", "is-active", unit)
	if st := strings.TrimSpace(string(out)); st != "" {
		return st
	}
	return "unknown"
}
