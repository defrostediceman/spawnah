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

type commandError struct {
	name   string
	action string
	err    error
	output string
}

func (c *commandError) Error() string { return fmt.Sprintf("%s %s: %v", c.name, c.action, c.err) }
func (c *commandError) Unwrap() error { return c.err }

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	// Only systemctl, udevadm, podman and systemd-vmspawn are run; arguments come from
	// a validated spec or are fixed.
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // see above
	// Interrupted, a command gets SIGTERM first: podman passes it on to the
	// container building a disk.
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

func udevadm(ctx context.Context, args ...string) error {
	_, err := runCommand(ctx, "udevadm", args...)
	return err
}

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

// Start and Restart clear a failed state first: systemd refuses to start a unit
// that hit its start limit.
func (s systemctl) Start(ctx context.Context, unit string) error {
	_, _ = s.run(ctx, "systemctl", "reset-failed", unit)
	return s.do(ctx, "start", unit)
}

func (s systemctl) Restart(ctx context.Context, unit string) error {
	_, _ = s.run(ctx, "systemctl", "reset-failed", unit)
	return s.do(ctx, "restart", unit)
}

// Stop clears a failed state too, which systemd otherwise keeps even after the
// unit file is gone.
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

// unitDetail is what a unit's state alone does not say.
type unitDetail struct {
	active, sub string // empty if systemd could not be asked
	result      string // how its last run ended
	// restarts is how often systemd has started it again by itself.
	restarts int64
	// queued is whether systemd has yet to act on it, as at boot.
	queued bool
	// lastStart is when it was last started, as systemd counts, and "0" if it
	// has not been since the host booted.
	lastStart string
	// lastUp is when it last stopped being up, or 0.
	lastUp int64
	// endedItself is whether its program ended before systemd set about
	// stopping it, and not after.
	endedItself bool
}

// waits reports whether the unit is between a stop and its next start.
func (d unitDetail) waits() bool {
	return d.active == "activating" && strings.HasPrefix(d.sub, "auto-restart")
}

// stranded reports whether the unit's next start came to nothing, as one does
// whose network fails to start: systemd leaves the unit waiting for good.
func (d unitDetail) stranded() bool {
	return d.sub == "auto-restart-queued" && !d.queued
}

// neverUp reports whether the unit is in one more start after some that failed.
// Its result is success again by then, and an ephemeral VM has as many restarts
// with nothing wrong. But a start comes as soon as the last run has been
// stopped, which takes less than five minutes, unless others came between.
func (d unitDetail) neverUp() bool {
	const stop = int64(5 * time.Minute / time.Microsecond)
	return d.active == "activating" && d.restarts >= 3 && (d.lastUp == 0 || number(d.lastStart)-d.lastUp > stop)
}

func (s systemctl) Detail(ctx context.Context, unit string) unitDetail {
	out, _ := s.run(ctx, "systemctl", "show", "--property=ActiveState,SubState,Result,NRestarts,Job,"+
		"InactiveExitTimestampMonotonic,ActiveExitTimestampMonotonic,ExecMainExitTimestampMonotonic", unit)
	return parseDetail(string(out))
}

func parseDetail(shown string) unitDetail {
	props := map[string]string{}
	for _, line := range strings.Split(shown, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	ended, stopped := number(props["ExecMainExitTimestampMonotonic"]), number(props["ActiveExitTimestampMonotonic"])
	return unitDetail{
		active: props["ActiveState"], sub: props["SubState"], result: props["Result"],
		restarts:    number(props["NRestarts"]),
		queued:      number(props["Job"]) > 0,
		lastStart:   props["InactiveExitTimestampMonotonic"],
		lastUp:      stopped,
		endedItself: ended > 0 && ended <= stopped,
	}
}

type credFailure struct {
	// index is the command's place among the unit's credential commands,
	// which are in the order of their credentials' names.
	index int
	how   string // "exit status 1", "killed by a signal"
	when  string // as systemd prints it
}

// credRunRe trusts only the line's tail: systemd prints argv unquoted, so it
// could imitate an outcome.
var credRunRe = regexp.MustCompile(`^ExecStartPre=\{ path=\S+ ; argv\[\]=\S+ internal cred-run .* ; stop_time=\[([^\]]*)\] ; pid=\d+ ; code=(\S+) ; status=(\d+)\S* \}$`)

func (s systemctl) Health(ctx context.Context, unit string) (int, []credFailure) {
	out, _ := s.run(ctx, "systemctl", "show", "-p", "NRestarts", "-p", "ExecStartPre", unit)
	return parseHealth(string(out))
}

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
		// systemd's exit status when it could not set up a unit's credentials,
		// most often an undecryptable file.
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
