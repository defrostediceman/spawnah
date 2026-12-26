// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/apply"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// cmdStartStop starts, stops or restarts the VMs and containers named, as
// podman's commands of those names do, and nothing else of the project.
func cmdStartStop(ctx context.Context, e env, cfg *config.Config, verb string, names []string) (int, error) {
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return exitError, err
	}
	picked := make([]host.Existing, 0, len(names))
	manual := map[string]bool{}
	for _, name := range names {
		kind, starts, ok := specKind(cfg, name)
		if !ok {
			vms := strings.Join(vmNames(cfg), ", ")
			if vms == "" {
				vms = "none"
			}
			return exitError, hint.New(fmt.Sprintf("no VM or container %q in the spec", name), "the spec's containers are: %s; its VMs: %s",
				containerNames(cfg), vms)
		}
		i := slices.IndexFunc(existing, func(x host.Existing) bool { return x.Kind == kind && x.Name == name })
		if i < 0 {
			return exitError, hint.New(fmt.Sprintf("%s has not been made on this host", name), "make it with: spawnah up")
		}
		if !slices.ContainsFunc(picked, func(x host.Existing) bool { return x.Kind == kind && x.Name == name }) {
			picked = append(picked, existing[i])
		}
		if e.installed && verb != "stop" {
			// Not guessed at: a VM started by hand must not come to start at
			// boot.
			was, ok := recordedGuest(existing[i])
			if !ok {
				return exitError, hint.New(fmt.Sprintf("%s: its unit has no record of whether it starts at boot", existing[i].ID()),
					"name the spec file with -f FILE, or have spawnah up write the unit again")
			}
			starts = !was.Manual
		}
		manual[existing[i].ID()] = !starts
	}
	var failed []string
	for _, f := range e.startStopEach(ctx, cfg, verb, picked, manual, existing) {
		fmt.Fprintf(e.stderr, "spawnah: %v\n", f.err)
		if h := hint.Of(f.err); h != "" {
			fmt.Fprintf(e.stderr, "hint: %s\n", h)
		}
		failed = append(failed, f.id)
	}
	if len(failed) > 0 {
		return exitError, fmt.Errorf("%s failed for %s", verb, strings.Join(failed, ", "))
	}
	return exitOK, nil
}

type failure struct {
	id  string
	err error
}

// startStopEach starts, stops or restarts each of picked, and says which
// failed. manual marks those kept from starting at boot.
func (e env) startStopEach(ctx context.Context, cfg *config.Config, verb string, picked []host.Existing, manual map[string]bool, existing []host.Existing) []failure {
	a := e.applier(cfg)
	var failed []failure
	down := map[string]error{}
	for _, x := range picked {
		var err error
		switch {
		case verb == "stop" && e.untilBoot:
			err = e.stopUntilBoot(ctx, a, x)
		case verb == "stop":
			err = a.Down(ctx, []host.Existing{x})
		case verb == "start" && x.Active:
			// Running already: only kept starting at boot, as up would.
			if !manual[x.ID()] {
				err = e.systemd.Enable(ctx, x.UnitName())
			}
		default:
			err = e.startOne(ctx, cfg, x, verb, !manual[x.ID()], existing, down)
		}
		if err != nil {
			failed = append(failed, failure{x.ID(), err})
		}
	}
	return failed
}

// stopUntilBoot stops x and leaves its unit enabled, if it was.
func (e env) stopUntilBoot(ctx context.Context, a *apply.Applier, x host.Existing) error {
	fmt.Fprintf(e.stdout, "%s: stopping\n", x.ID())
	err := e.systemd.Stop(ctx, x.UnitName())
	if err == nil && x.Kind == resource.KindVM {
		err = a.ClearTrouble(x.Project, x.Name)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", x.ID(), err)
	}
	if x.Disabled {
		fmt.Fprintf(e.stdout, "%s: stopped; it does not start at boot, and --until-boot leaves that as it was\n", x.ID())
		return nil
	}
	path := e.untilBootNote(x)
	err = os.MkdirAll(filepath.Dir(path), 0o755) //nolint:gosec // status --check reads it as any user
	if err == nil {
		err = os.WriteFile(path, []byte(e.systemd.Detail(ctx, x.UnitName()).lastStart), 0o644) //nolint:gosec // likewise
	}
	if err != nil {
		return hint.Wrap(fmt.Errorf("%s: stopped, but that it is to stay so was not noted: %w", x.ID(), err),
			"spawnah refresh may start it, and status --check call it wrong")
	}
	fmt.Fprintf(e.stdout, "%s: stopped, and starts again at the next boot\n", x.ID())
	return nil
}

// untilBootNote is a file that says a VM or container is stopped until the
// next boot: systemd knows only that it is enabled and not up. It goes with
// /run at that boot, and holds when the unit was last started, so that it
// means nothing once anything has started it again. No machine's directory
// beside it has a name without a "-".
func (e env) untilBootNote(x host.Existing) string {
	return filepath.Join(e.dataRoot, "/run/spawnah/stopped", x.UnitName())
}

func (e env) stoppedUntilBoot(ctx context.Context, x host.Existing) bool {
	at, err := os.ReadFile(e.untilBootNote(x))
	return err == nil && string(at) == e.systemd.Detail(ctx, x.UnitName()).lastStart
}

// startOne starts or restarts x. down holds the networks that have just failed
// to start, by unit, and why: each takes its time over that, so none is tried
// again for the next VM or container on it.
func (e env) startOne(ctx context.Context, cfg *config.Config, x host.Existing, verb string, enable bool, existing []host.Existing, down map[string]error) error {
	a := e.applier(cfg)
	if what := a.Missing(x); what != "" {
		return hint.New(fmt.Sprintf("%s: %s is not there", x.ID(), what), "make it again with: spawnah up")
	}
	networks := requiredUnits(x.UnitPath)
	for _, unit := range networks {
		for _, n := range existing {
			if n.Kind != resource.KindNetwork || n.UnitName() != unit {
				continue
			}
			var err error
			// down kept its networks from starting at boot too.
			if enable && n.Disabled {
				err = e.systemd.Enable(ctx, unit)
			}
			if err == nil {
				err = down[unit]
			}
			// systemd refuses to try one that has failed too often of late, and
			// x with it, unless it is started for itself.
			if err == nil && e.systemd.State(ctx, unit) == "failed" {
				err = hint.Wrap(e.systemd.Start(ctx, unit), "see why with: journalctl -e -u %s", unit)
				down[unit] = err
			}
			if err != nil {
				return fmt.Errorf("%s: %w", n.ID(), err)
			}
		}
	}
	if enable {
		if err := e.systemd.Enable(ctx, x.UnitName()); err != nil {
			return fmt.Errorf("%s: %w", x.ID(), err)
		}
	}
	// Asked for by someone, it is a new beginning: a VM held back for being
	// in trouble is not made to wait.
	if x.Kind == resource.KindVM {
		if err := a.ClearTrouble(x.Project, x.Name); err != nil {
			return fmt.Errorf("%s: %w", x.ID(), err)
		}
	}
	var err error
	if verb == "start" {
		fmt.Fprintf(e.stdout, "%s: starting\n", x.ID())
		err = e.systemd.Start(ctx, x.UnitName())
	} else {
		fmt.Fprintf(e.stdout, "%s: restarting\n", x.ID())
		err = e.systemd.Restart(ctx, x.UnitName())
	}
	if err != nil {
		for _, unit := range networks {
			if e.systemd.State(ctx, unit) == "failed" {
				down[unit] = hint.New("it failed to start", "see why with: journalctl -e -u %s", unit)
			}
		}
		return hint.Wrap(fmt.Errorf("%s: %w", x.ID(), err), "see why with: journalctl -e -u %s", x.UnitName())
	}
	return nil
}

func requiredUnits(path string) []string {
	f, err := os.Open(path) //nolint:gosec // one of spawnah's own units
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "Requires="); ok {
			out = append(out, strings.Fields(v)...)
		}
	}
	return out
}

func specKind(cfg *config.Config, name string) (resource.Kind, bool, bool) {
	if v, ok := cfg.VMs[name]; ok {
		return resource.KindVM, v.Starts(), true
	}
	if ct, ok := cfg.Containers[name]; ok {
		return resource.KindContainer, ct.Starts(), true
	}
	return "", false, false
}
