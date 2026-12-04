// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/defrostediceman/spawnah/internal/image"
)

// runCommand runs a host command and returns its standard output. On failure
// the error carries what the command wrote to standard error.
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	// Only systemctl and podman are run, with arguments from a validated spec.
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // see above
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%s %s: %w: %s", name, args[0], err, msg)
		}
		return out, fmt.Errorf("%s %s: %w", name, args[0], err)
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
