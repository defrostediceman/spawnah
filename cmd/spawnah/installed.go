// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// installedTargets is the project of the VMs and containers named, for a
// command run where there is no spec. Each is found among what is installed
// on the host by its name as spawnah ps shows it: NAME, vm.NAME,
// container.NAME, or any of those after PROJECT/; with networks, a network
// too. The spec it gives knows only the project, those names and the few
// settings the commands read, as their units record them.
func installedTargets(e env, args []string, networks bool) (*config.Config, error) {
	xs, err := installedList(e, networks)
	if err != nil {
		return nil, err
	}
	what := "VM or container"
	if networks {
		what = "VM, container or network"
	}
	cfg := &config.Config{VMs: map[string]config.VM{}, Containers: map[string]config.Container{}, Networks: map[string]config.Network{}}
	for _, arg := range args {
		found := installedAs(xs, arg)
		switch {
		case len(found) == 0 && len(xs) == 0:
			return nil, hint.New(fmt.Sprintf("no spec here, and no %s is installed for %q", what, arg), "name the spec file with -f FILE")
		case len(found) == 0:
			return nil, hint.New(fmt.Sprintf("no spec here, and no %s %q is installed", what, arg),
				"name one as spawnah ps does: %s; or the spec with -f FILE", installedNames(xs))
		case len(found) > 1:
			return nil, hint.New(fmt.Sprintf("%q is installed more than once", arg), "name the one meant: %s", installedNames(found))
		}
		x := found[0]
		if cfg.Project != "" && cfg.Project != x.Project {
			return nil, hint.New(fmt.Sprintf("the names are of two projects, %s and %s", cfg.Project, x.Project), "run it once for each project")
		}
		cfg.Project = x.Project
		was, _ := recordedGuest(x)
		starts := !was.Manual
		switch x.Kind {
		case resource.KindVM:
			cfg.VMs[x.Name] = config.VM{Autostart: &starts, LogConsole: was.LogConsole, Memory: config.Size(was.Memory)}
		case resource.KindContainer:
			cfg.Containers[x.Name] = config.Container{Autostart: &starts}
		default:
			cfg.Networks[x.Name] = config.Network{}
		}
		// No spec has both, but a unit can be left from before the other.
		if _, ok := cfg.VMs[x.Name]; ok {
			if _, ok := cfg.Containers[x.Name]; ok {
				return nil, hint.New(fmt.Sprintf("%s is installed both as a VM and as a container", x.Name), "name one of them at a time")
			}
		}
	}
	return cfg, nil
}

func installedList(e env, networks bool) ([]host.Existing, error) {
	discover := host.DiscoverGuests
	if networks {
		discover = host.DiscoverAll
	}
	xs, err := discover(e.unitDir)
	// Only names a spec could give: no other project's machine can be made of
	// them, as a-b's c would be a's b-c.
	return slices.DeleteFunc(xs, func(x host.Existing) bool {
		return !config.ValidProject(x.Project) || !config.ValidName(x.Name)
	}), err
}

func installedAs(xs []host.Existing, arg string) []host.Existing {
	project, id, scoped := strings.Cut(arg, "/")
	if !scoped {
		project, id = "", arg
	}
	var found []host.Existing
	guests := false
	for _, x := range xs {
		if (project == "" || x.Project == project) && (id == x.Name || id == x.ID()) {
			found = append(found, x)
			guests = guests || x.Kind != resource.KindNetwork
		}
	}
	// A name is a guest's before a network's: network.NAME is the network.
	if guests {
		found = slices.DeleteFunc(found, func(x host.Existing) bool { return x.Kind == resource.KindNetwork })
	}
	return found
}

func installedNames(xs []host.Existing) string {
	names := make([]string, 0, len(xs))
	for _, x := range xs {
		names = append(names, x.Project+"/"+x.ID())
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// installedCp is installedTargets for cp's two sides, of which one, NAME:PATH,
// starts with a name.
func installedCp(e env, sides []string) (*config.Config, error) {
	xs, err := installedList(e, false)
	if err != nil {
		return nil, err
	}
	var names, installed []string
	for _, s := range sides {
		name, _, ok := cpName(s)
		if !ok {
			continue
		}
		names = append(names, name)
		if len(installedAs(xs, name)) > 0 {
			installed = append(installed, name)
		}
	}
	switch {
	case len(installed) > 1:
		return nil, errCpBetween
	case len(installed) == 1:
		names = installed
	case len(names) > 1:
		names = names[:1]
	}
	return installedTargets(e, names, false)
}

// recordedGuest is the spec a VM's or container's unit was made from, and
// false for a unit with none on record. What a container's shares with a VM's
// has the same name and meaning in both.
func recordedGuest(x host.Existing) (resource.VM, bool) {
	var spec resource.VM
	if x.Kind == resource.KindNetwork || json.Unmarshal([]byte(x.Spec), &spec) != nil {
		return resource.VM{}, false
	}
	return spec, true
}

// specName is the name the spec has for a VM or container named as spawnah ps
// shows it: vm.NAME or container.NAME, after PROJECT/ when it is the spec's.
func specName(cfg *config.Config, name string) string {
	name = strings.TrimPrefix(name, cfg.Project+"/")
	if bare, ok := strings.CutPrefix(name, "vm."); ok {
		if _, isVM := cfg.VMs[bare]; isVM {
			return bare
		}
	}
	if bare, ok := strings.CutPrefix(name, "container."); ok {
		if _, isCt := cfg.Containers[bare]; isCt {
			return bare
		}
	}
	return name
}
