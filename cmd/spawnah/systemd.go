// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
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

// Start and Restart first clear a failed state: a unit systemd gave up on
// for starting too often refuses to be started until that is done, and a
// start that is asked for is a new beginning.
func (s systemctl) Start(ctx context.Context, unit string) error {
	_, _ = s.run(ctx, "systemctl", "reset-failed", unit)
	return s.do(ctx, "start", unit)
}

func (s systemctl) Restart(ctx context.Context, unit string) error {
	_, _ = s.run(ctx, "systemctl", "reset-failed", unit)
	return s.do(ctx, "restart", unit)
}

// Stop also clears a failed state: a unit stopped while it was starting, or
// one systemd had given up, is otherwise left listed as failed, and stays
// listed after its file has been removed.
func (s systemctl) Stop(ctx context.Context, unit string) error {
	err := s.do(ctx, "stop", unit)
	_, _ = s.run(ctx, "systemctl", "reset-failed", unit)
	return err
}

func (s systemctl) State(ctx context.Context, unit string) string {
	// is-active exits non-zero for anything but "active" and still prints the state.
	out, _ := s.run(ctx, "systemctl", "is-active", unit)
	if st := strings.TrimSpace(string(out)); st != "" {
		return st
	}
	return "unknown"
}

// Disabled is only what systemd calls "disabled": anything else, not being
// able to ask included, is not a unit someone turned off.
func (s systemctl) Disabled(ctx context.Context, unit string) bool {
	out, _ := s.run(ctx, "systemctl", "is-enabled", unit)
	return strings.TrimSpace(string(out)) == "disabled"
}

// credFailure is a credential command whose last run did not succeed.
type credFailure struct {
	// index is the command's place among the unit's credential commands,
	// which are in the order of their credentials' names.
	index int
	how   string // "exit status 1", "killed by a signal"
	when  string // as systemd prints it
}

// credRunRe matches what systemctl shows for one of a unit's credential
// commands, and takes the outcome from the end of it. systemd prints the
// command's words as they are, unquoted, and they may hold anything, an
// imitation of the outcome included: so nothing is read out of them, and the
// outcome is the one the line ends with. A command that has not run, or is
// running, ends "code=(null) ; status=0/0".
var credRunRe = regexp.MustCompile(`^ExecStartPre=\{ path=\S+ ; argv\[\]=\S+ internal cred-run .* ; stop_time=\[([^\]]*)\] ; pid=\d+ ; code=(\S+) ; status=(\d+)\S* \}$`)

func (s systemctl) Health(ctx context.Context, unit string) (int, []credFailure) {
	out, _ := s.run(ctx, "systemctl", "show", "-p", "NRestarts", "-p", "ExecStartPre", unit)
	return parseHealth(string(out))
}

// parseHealth returns -1 restarts when systemd did not say.
func parseHealth(shown string) (restarts int, failed []credFailure) {
	restarts = -1
	index := 0
	for _, line := range strings.Split(shown, "\n") {
		if n, ok := strings.CutPrefix(line, "NRestarts="); ok {
			if v, err := strconv.Atoi(n); err == nil {
				restarts = v
			}
			continue
		}
		// systemd's own exit status for a start whose credentials it could
		// not set up, which it reports on the first command it would have
		// run: an encrypted file it cannot decrypt, most often.
		if strings.HasPrefix(line, "ExecStartPre=") && strings.HasSuffix(line, " ; status=243 }") {
			failed = append(failed, credFailure{index: -1, how: "an encrypted credential or secret could not be decrypted"})
			if credRunRe.MatchString(line) {
				index++
			}
			continue
		}
		m := credRunRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		switch {
		case m[2] == "exited" && m[3] != "0":
			failed = append(failed, credFailure{index: index, how: "exit status " + m[3], when: m[1]})
		case m[2] == "killed" || m[2] == "dumped":
			failed = append(failed, credFailure{index: index, how: "killed by a signal", when: m[1]})
		}
		index++
	}
	return restarts, failed
}
