// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// cmdStartStop starts, stops or restarts the VMs and containers named, as
// podman's commands of those names do, and nothing else of the project.
//
// stop is down for those named: they stay stopped, at boot too, until they
// are started again, by start or by up. start and restart keep them
// starting at boot again, unless the spec says they start by hand. Neither
// builds anything: what up has not made, or what it made that has gone, is
// up's to make. Each name is done whatever became of the ones before it,
// and the ones that failed are named at the end.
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
		manual[existing[i].ID()] = !starts
	}
	a := e.applier(cfg)
	var failed []string
	for _, x := range picked {
		var err error
		switch {
		case verb == "stop":
			err = a.Down(ctx, []host.Existing{x})
		case verb == "start" && x.Active:
			// Running already: only kept starting at boot, as up would.
			if !manual[x.ID()] {
				err = e.systemd.Enable(ctx, x.UnitName())
			}
		default:
			err = e.startOne(ctx, cfg, x, verb, !manual[x.ID()], existing)
		}
		if err != nil {
			fmt.Fprintf(e.stderr, "spawnah: %v\n", err)
			if h := hint.Of(err); h != "" {
				fmt.Fprintf(e.stderr, "hint: %s\n", h)
			}
			failed = append(failed, x.ID())
		}
	}
	if len(failed) > 0 {
		return exitError, fmt.Errorf("%s failed for %s", verb, strings.Join(failed, ", "))
	}
	return exitOK, nil
}

// startOne starts or restarts x, which a stop or down may have kept from
// starting at boot, with the networks it needs.
func (e env) startOne(ctx context.Context, cfg *config.Config, x host.Existing, verb string, enable bool, existing []host.Existing) error {
	a := e.applier(cfg)
	if what := a.Missing(x); what != "" {
		return hint.New(fmt.Sprintf("%s: %s is not there", x.ID(), what), "make it again with: spawnah up")
	}
	if enable {
		// down kept its networks from starting at boot too. The unit pulls
		// them in either way; enabled, they are as up leaves them.
		for _, unit := range requiredUnits(x.UnitPath) {
			for _, n := range existing {
				if n.Kind == resource.KindNetwork && n.UnitName() == unit && n.Disabled {
					if err := e.systemd.Enable(ctx, unit); err != nil {
						return fmt.Errorf("%s: %w", n.ID(), err)
					}
				}
			}
		}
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
		return hint.Wrap(fmt.Errorf("%s: %w", x.ID(), err), "see why with: journalctl -e -u %s", x.UnitName())
	}
	return nil
}

// requiredUnits are the units a unit file names in its Requires= lines.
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

// specKind is whether name is a VM or a container in the spec, and whether
// it is started at boot and by up.
func specKind(cfg *config.Config, name string) (resource.Kind, bool, bool) {
	if v, ok := cfg.VMs[name]; ok {
		return resource.KindVM, v.Starts(), true
	}
	if ct, ok := cfg.Containers[name]; ok {
		return resource.KindContainer, ct.Starts(), true
	}
	return "", false, false
}
