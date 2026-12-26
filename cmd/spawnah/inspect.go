// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

const inspectUsage = "usage: spawnah inspect [-f FILE] [--format TEMPLATE] NAME..."

// inspectInfo is all spawnah knows of one VM, container or network on this
// host.
type inspectInfo struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	Project      string   `json:"project"`
	Unit         string   `json:"unit"`
	UnitFile     string   `json:"unit_file"`
	Machine      string   `json:"machine"`
	State        string   `json:"state"`
	Restarts     *int     `json:"restarts"`
	Address      string   `json:"address"`
	MAC          string   `json:"mac"`
	Subnet       string   `json:"subnet"`
	Bridge       string   `json:"bridge"`
	Notes        []string `json:"notes"`
	StartsAtBoot bool     `json:"starts_at_boot"`
	Edited       bool     `json:"edited"`
	ImageDigest  string   `json:"image_digest"`
	Base         string   `json:"base"`
	Disk         string   `json:"disk,omitempty"`
	Root         string   `json:"root"`
	// Cards are its network cards as up last made them, in the guest's order.
	Cards []inspectCard `json:"cards"`
	// Spec is what up last made it from, as spawnah resolved it: what it
	// runs as now, which a spec edited since may no longer ask for.
	Spec json.RawMessage `json:"spec"`
}

// inspectCard is one network card: Bridge is the bridge its Tap is on, the
// network's own or the host's.
type inspectCard struct {
	Network    string `json:"network"`
	HostBridge string `json:"host_bridge"`
	Bridge     string `json:"bridge"`
	Tap        string `json:"tap"`
	MAC        string `json:"mac"`
	IP         string `json:"ip"`
}

func cardsOf(x host.Existing) []inspectCard {
	out := []inspectCard{}
	card := func(n resource.NIC) inspectCard {
		c := inspectCard{Network: n.Network, HostBridge: n.HostBridge, Bridge: n.Bridge, Tap: n.Tap, MAC: n.MAC, IP: n.IP}
		if c.Bridge == "" {
			c.Bridge = c.HostBridge
		}
		return c
	}
	switch x.Kind {
	case resource.KindVM:
		var vm resource.VM
		if json.Unmarshal([]byte(x.Spec), &vm) != nil {
			return out
		}
		if vm.Network != "" || vm.HostBridge != "" {
			out = append(out, card(resource.NIC{Network: vm.Network, Bridge: vm.Bridge, HostBridge: vm.HostBridge,
				MAC: vm.MAC, IP: vm.IP, Tap: unit.TapName(vm.Machine)}))
		}
		for _, n := range vm.NICs {
			out = append(out, card(n))
		}
	case resource.KindContainer:
		var ct resource.Container
		if json.Unmarshal([]byte(x.Spec), &ct) != nil {
			return out
		}
		for i, n := range ct.NICs {
			c := card(n)
			if i == 0 {
				c.IP = ct.IP
			}
			out = append(out, c)
		}
	}
	return out
}

// cmdInspect prints what spawnah knows of the VMs, containers and networks
// named, as podman inspect does: a JSON list, or each through a template.
func cmdInspect(ctx context.Context, e env, cfg *config.Config, names []string, format string) (err error) {
	var tmpl *template.Template
	if format != "" {
		// Every name of the JSON is there, unset or not; one under spec
		// that is not set, or a typo, is "<no value>", as in podman.
		tmpl, err = template.New("format").Parse(format) //nolint:gosec // the user's own, over plain data
		if err != nil {
			return hint.Wrap(fmt.Errorf("--format: %w", err), "a Go template over the JSON's names, such as '{{.state}} {{.address}}'")
		}
	}
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return err
	}
	var rows []statusRow
	if e.installed {
		rows = e.installedRows(ctx, existing)
	} else {
		rows = e.statusRows(ctx, cfg)
	}
	out := []inspectInfo{}
	var missing []string
	for _, name := range names {
		x, err := inspectFind(cfg, existing, name)
		if err != nil {
			fmt.Fprintf(e.stderr, "spawnah: %v\n", err)
			if h := hint.Of(err); h != "" {
				fmt.Fprintf(e.stderr, "hint: %s\n", h)
			}
			missing = append(missing, name)
			continue
		}
		out = append(out, e.inspectOne(cfg, x, rows))
	}
	defer func() {
		if len(missing) > 0 && err == nil {
			err = fmt.Errorf("inspect found nothing for %s", strings.Join(missing, ", "))
		}
	}()
	if tmpl == nil {
		if len(out) == 0 {
			return nil
		}
		return writeJSON(e.stdout, out)
	}
	for _, info := range out {
		data, err := json.Marshal(info)
		if err != nil {
			return err
		}
		// Numbers as they are written, not as floats: 2147483648, not
		// 2.147483648e+09.
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, m); err != nil {
			return hint.Wrap(fmt.Errorf("--format: %w", err), "the names are the JSON's, in lower case, such as {{.state}}; spawnah inspect %s, without --format, shows them", info.Name)
		}
		fmt.Fprintln(e.stdout, strings.TrimSuffix(buf.String(), "\n"))
	}
	return nil
}

func (e env) inspectOne(cfg *config.Config, x host.Existing, rows []statusRow) inspectInfo {
	info := inspectInfo{
		ID: x.ID(), Kind: kindWord(x.ID()), Name: x.Name, Project: x.Project,
		Unit: x.UnitName(), UnitFile: x.UnitPath,
		StartsAtBoot: !x.Disabled, Edited: x.Edited,
		ImageDigest: x.ImageDigest, Base: x.Base,
		State: "inactive", Notes: []string{}, Cards: cardsOf(x),
	}
	if x.Active {
		info.State = "active"
	}
	if i := slices.IndexFunc(rows, func(r statusRow) bool { return r.ID == x.ID() }); i >= 0 {
		r := rows[i]
		info.State, info.Restarts, info.Address, info.MAC, info.Subnet, info.Bridge = r.State, r.Restarts, r.Address, r.MAC, r.Subnet, r.Bridge
		if r.Notes != nil {
			info.Notes = r.Notes
		}
	}
	// A unit written before the spec was recorded in it has none: an empty
	// one, so that {{.spec.memory}} is "<no value>" for it too.
	info.Spec = json.RawMessage("{}")
	if x.Spec != "" && json.Valid([]byte(x.Spec)) {
		info.Spec = json.RawMessage(x.Spec)
	}
	if what := e.applier(cfg).Missing(x); e.root && what != "" && x.Kind != resource.KindNetwork && (x.Kind != resource.KindContainer || x.Base != "") {
		info.Notes = append(info.Notes, fmt.Sprintf("%s: %s is not there; make it again with: spawnah up", x.ID(), what))
	}
	switch x.Kind {
	case resource.KindVM:
		info.Machine = resource.MachineName(x.Project, x.Name)
		var spec resource.VM
		if json.Unmarshal([]byte(x.Spec), &spec) != nil || spec.UKI == "" {
			info.Disk = filepath.Join(e.dataRoot, resource.VMDir(x.Project, x.Name), "disk.raw")
		}
		if v, ok := cfg.VMs[x.Name]; ok && !v.Starts() {
			info.StartsAtBoot = false
		}
	case resource.KindContainer:
		info.Machine = resource.MachineName(x.Project, x.Name)
		if x.Base != "" {
			info.Root = filepath.Join(e.dataRoot, image.Tree{Name: x.Base}.Root(e.cacheDir))
		}
		if ct, ok := cfg.Containers[x.Name]; ok && !ct.Starts() {
			info.StartsAtBoot = false
		}
	}
	return info
}

func inspectFind(cfg *config.Config, existing []host.Existing, name string) (host.Existing, error) {
	match := func(f func(x host.Existing) bool) (host.Existing, bool) {
		i := slices.IndexFunc(existing, f)
		if i < 0 {
			return host.Existing{}, false
		}
		return existing[i], true
	}
	if x, ok := match(func(x host.Existing) bool { return x.ID() == name }); ok {
		return x, nil
	}
	kind, inSpec := inspectKind(cfg, name)
	if inSpec {
		if x, ok := match(func(x host.Existing) bool { return x.Kind == kind && x.Name == name }); ok {
			return x, nil
		}
		return host.Existing{}, hint.New(fmt.Sprintf("%s has not been made on this host", name), "make it with: spawnah up")
	}
	if x, ok := match(func(x host.Existing) bool { return x.Name == name && x.Kind != resource.KindNetwork }); ok {
		return x, nil
	}
	if x, ok := match(func(x host.Existing) bool { return x.Name == name }); ok {
		return x, nil
	}
	nets := slices.Sorted(maps.Keys(cfg.Networks))
	vms := vmNames(cfg)
	none := func(s []string) string {
		if len(s) == 0 {
			return "none"
		}
		return strings.Join(s, ", ")
	}
	return host.Existing{}, hint.New(fmt.Sprintf("no VM, container or network %q here or in the spec", name),
		"the spec's containers are: %s; its VMs: %s; its networks: %s", containerNames(cfg), none(vms), none(nets))
}

func inspectKind(cfg *config.Config, name string) (resource.Kind, bool) {
	if kind, _, ok := specKind(cfg, name); ok {
		return kind, true
	}
	if _, ok := cfg.Networks[name]; ok {
		return resource.KindNetwork, true
	}
	return "", false
}
