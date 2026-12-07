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
)

const inspectUsage = "usage: spawnah inspect [-f FILE] [--format TEMPLATE] NAME..."

// inspectInfo is all spawnah knows of one VM, container or network on this
// host. It is printed as JSON, and --format's template reads the same
// names: {{.state}}, {{.spec.memory}}. Every one is there, if empty. The
// names are part of spawnah's interface.
type inspectInfo struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Project string `json:"project"`
	// Unit is the systemd unit that runs it, and UnitFile where it is.
	Unit     string `json:"unit"`
	UnitFile string `json:"unit_file"`
	// Machine is a VM's or container's name to machinectl.
	Machine string `json:"machine"`
	// State, Restarts, Address, MAC, Subnet and Notes are as status shows
	// them.
	State    string   `json:"state"`
	Restarts *int     `json:"restarts"`
	Address  string   `json:"address"`
	MAC      string   `json:"mac"`
	Subnet   string   `json:"subnet"`
	Notes    []string `json:"notes"`
	// StartsAtBoot is false once stop or down has kept it from starting
	// at boot, and for one that starts by hand.
	StartsAtBoot bool `json:"starts_at_boot"`
	// Edited is whether its unit was changed by hand since spawnah wrote it.
	Edited bool `json:"edited"`
	// ImageDigest is the image a VM's disk was built from, where the
	// registry could be asked then.
	ImageDigest string `json:"image_digest"`
	// Base is the cached disk a VM's was copied from, or the unpacked image
	// a container runs from, as spawnah image ls names them.
	Base string `json:"base"`
	// Disk is a VM's own disk; Root, the unpacked image a container runs.
	Disk string `json:"disk"`
	Root string `json:"root"`
	// Spec is what up last made it from, as spawnah resolved it: what it
	// runs as now, which a spec edited since may no longer ask for.
	Spec json.RawMessage `json:"spec"`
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
	rows := e.statusRows(ctx, cfg)
	out := []inspectInfo{}
	// As podman's: each name that is found is shown, and the others said.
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
		// The template reads the JSON's names, not Go's.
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
		State: "inactive", Notes: []string{},
	}
	if x.Active {
		info.State = "active"
	}
	if i := slices.IndexFunc(rows, func(r statusRow) bool { return r.ID == x.ID() }); i >= 0 {
		r := rows[i]
		info.State, info.Restarts, info.Address, info.MAC, info.Subnet = r.State, r.Restarts, r.Address, r.MAC, r.Subnet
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
	// What up made for it that has gone since, as start would refuse it for.
	// Only root can see in spawnah's directories, and a unit of an older
	// spawnah's does not say which unpacked image it runs.
	if what := e.applier(cfg).Missing(x); e.root && what != "" && x.Kind != resource.KindNetwork && (x.Kind != resource.KindContainer || x.Base != "") {
		info.Notes = append(info.Notes, fmt.Sprintf("%s: %s is not there; make it again with: spawnah up", x.ID(), what))
	}
	switch x.Kind {
	case resource.KindVM:
		info.Machine = resource.MachineName(x.Project, x.Name)
		info.Disk = filepath.Join(e.dataRoot, resource.VMDir(x.Project, x.Name), "disk.raw")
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

// inspectFind is the VM, container or network on this host that name is:
// one of the spec's by its name, a VM before a network of the same name,
// or by its ID, as network.lan; or one the spec no longer has.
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

// inspectKind is whether name is a VM, a container or a network in the
// spec; a VM or container before a network of the same name.
func inspectKind(cfg *config.Config, name string) (resource.Kind, bool) {
	if kind, _, ok := specKind(cfg, name); ok {
		return kind, true
	}
	if _, ok := cfg.Networks[name]; ok {
		return resource.KindNetwork, true
	}
	return "", false
}
