// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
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
// builds anything: what up has not made is up's to make.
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
			return exitError, hint.New(fmt.Sprintf("no VM or container %q in the spec", name), "the spec's containers are: %s; its VMs: %s",
				containerNames(cfg), strings.Join(vmNames(cfg), ", "))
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
	if verb == "stop" {
		return exitOK, e.applier(cfg).Down(ctx, picked)
	}
	for _, x := range picked {
		id := x.ID()
		unitName := x.UnitName()
		if !manual[id] {
			if err := e.systemd.Enable(ctx, unitName); err != nil {
				return exitError, fmt.Errorf("%s: %w", id, err)
			}
		}
		if x.Kind == resource.KindVM {
			// Asked for by someone, it is a new beginning: a VM held back
			// for being in trouble is not made to wait.
			if err := e.applier(cfg).ClearTrouble(x.Project, x.Name); err != nil {
				return exitError, fmt.Errorf("%s: %w", id, err)
			}
		}
		if verb == "start" {
			if x.Active {
				continue
			}
			fmt.Fprintf(e.stdout, "%s: starting\n", id)
			err = e.systemd.Start(ctx, unitName)
		} else {
			fmt.Fprintf(e.stdout, "%s: restarting\n", id)
			err = e.systemd.Restart(ctx, unitName)
		}
		if err != nil {
			return exitError, hint.Wrap(fmt.Errorf("%s: %w", id, err), "see why with: spawnah logs %s", x.Name)
		}
	}
	return exitOK, nil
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
