// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package plan works out what has to change to make the host match the spec.
package plan

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

type Op int

const (
	Create  Op = iota
	Update     // re-render and restart; a VM keeps its disk
	Replace    // VM only: disk is rebuilt, data on it is lost
	Delete
	Start // matches the spec but is not running
	// Refresh is for an ephemeral VM whose image has moved: a new disk is
	// put by for its next start. Nothing is stopped and nothing lost, since
	// such a VM keeps nothing on its disk.
	Refresh
)

// String is the op's name, as `plan --json` gives it.
func (o Op) String() string {
	return map[Op]string{Create: "create", Update: "update", Replace: "replace", Delete: "delete", Start: "start", Refresh: "refresh"}[o]
}

type Action struct {
	Op Op
	// Desired is set for everything except Delete.
	Desired *resource.Resource
	// Existing is set for everything except Create.
	Existing *host.Existing
	// Changes names the settings that differ, for Update and Replace. Empty
	// when the spec is the same and only spawnah's rendering of it changed.
	Changes []string
}

func (a Action) ID() string {
	if a.Desired != nil {
		return a.Desired.ID()
	}
	return a.Existing.ID()
}

func (a Action) Kind() resource.Kind {
	if a.Desired != nil {
		return a.Desired.Kind
	}
	return a.Existing.Kind
}

// Destructive reports whether applying the action loses data.
func (a Action) Destructive() bool {
	return a.Op == Replace || (a.Op == Delete && a.Kind() == resource.KindVM)
}

// Diff returns the actions in the order they must be applied: VMs that are
// going away first, then networks, then VMs, then networks that are going
// away. That keeps every VM's network alive for as long as the VM uses it.
func Diff(desired []resource.Resource, existing []host.Existing) []Action {
	return DiffReplacing(desired, existing, nil)
}

// Asked is the reason a plan gives for replacing a VM that was named to be.
const Asked = "asked for with --replace"

// DiffReplacing is Diff with the named VMs replaced whatever else is or is
// not to change about them: for a disk to be built again as the image has
// it. A VM that does not exist yet is created, as it would be anyway.
func DiffReplacing(desired []resource.Resource, existing []host.Existing, replace []string) []Action {
	type key struct {
		kind resource.Kind
		name string
	}
	have := map[key]*host.Existing{}
	for i := range existing {
		have[key{existing[i].Kind, existing[i].Name}] = &existing[i]
	}

	var vmDeletes, nets, vms, netDeletes []Action
	want := map[key]bool{}
	for i := range desired {
		d := &desired[i]
		k := key{d.Kind, d.Name}
		want[k] = true
		e := have[k]

		var a Action
		switch {
		case e == nil:
			a = Action{Op: Create, Desired: d}
		case d.Kind == resource.KindVM && slices.Contains(replace, d.Name):
			a = Action{Op: Replace, Desired: d, Existing: e, Changes: append([]string{Asked}, changes(d.SpecJSON(), e.Spec)...)}
		case d.Kind == resource.KindVM && e.DiskHash != d.DiskHash:
			a = Action{Op: Replace, Desired: d, Existing: e, Changes: changes(d.SpecJSON(), e.Spec)}
		case d.Kind == resource.KindContainer && d.ImageDigest != "" && d.ImageDigest != e.ImageDigest:
			// A container keeps nothing of its own, so a moved tag, or one
			// whose image was not on record, costs it only a restart onto the
			// image as it now is.
			why := "image (" + d.Container.Image + " has moved)"
			if e.ImageDigest == "" {
				why = "image (what it runs is not on record)"
			}
			a = Action{Op: Update, Desired: d, Existing: e, Changes: append([]string{why}, changes(d.SpecJSON(), e.Spec)...)}
		case d.ImageDigest != "" && e.ImageDigest != "" && d.ImageDigest != e.ImageDigest:
			// The name is the same and no longer means the same image.
			a = Action{Op: Replace, Desired: d, Existing: e,
				Changes: append([]string{"image (" + d.VM.Image + " has moved)"}, changes(d.SpecJSON(), e.Spec)...)}
			if d.VM.Ephemeral && e.Hash == d.Hash {
				a.Op = Refresh
				// A refresh writes the unit again without a restart.
				if e.Edited {
					a.Changes = append(a.Changes, "unit file (changed by hand; as spawnah wrote it again from the VM's next start)")
				}
			}
		case d.Kind == resource.KindVM && d.VM != nil && d.VM.Ephemeral && d.ImageDigest != "" && e.ImageDigest == "" && e.Hash == d.Hash && e.Active && !e.Edited:
			// A disk built while the image could not be looked up has
			// nothing on record to tell a moved tag by. An ephemeral VM
			// keeps nothing on its disk, so it is given one of the image as
			// it now is, and that is recorded. Only one that is running: a
			// refresh starts a VM that is not, and one that was stopped on
			// purpose is not to be started by a timer for this.
			a = Action{Op: Refresh, Desired: d, Existing: e,
				Changes: []string{"image (what its disk was built from is not on record)"}}
		case e.Hash != d.Hash:
			a = Action{Op: Update, Desired: d, Existing: e, Changes: changes(d.SpecJSON(), e.Spec)}
		case e.Edited:
			// The spec is the same and the unit is not what was written
			// from it: it is written again.
			a = Action{Op: Update, Desired: d, Existing: e, Changes: []string{"unit file (changed by hand since spawnah wrote it)"}}
		case d.Kind == resource.KindVM && d.VM != nil && d.VM.Manual,
			d.Kind == resource.KindContainer && d.Container != nil && d.Container.Manual:
			// Neither stopped nor kept from boot is anything to put right
			// for a VM that is started by hand.
			continue
		case !e.Active || e.Disabled:
			a = Action{Op: Start, Desired: d, Existing: e}
		default:
			continue
		}
		if d.Kind == resource.KindNetwork {
			nets = append(nets, a)
		} else {
			vms = append(vms, a)
		}
	}
	for i := range existing {
		e := &existing[i]
		if want[key{e.Kind, e.Name}] {
			continue
		}
		a := Action{Op: Delete, Existing: e}
		if e.Kind == resource.KindNetwork {
			netDeletes = append(netDeletes, a)
		} else {
			vmDeletes = append(vmDeletes, a)
		}
	}

	out := append(vmDeletes, nets...)
	out = append(out, vms...)
	return append(out, netDeletes...)
}

// DestroyAll returns the actions that remove everything that exists.
func DestroyAll(existing []host.Existing) []Action {
	return Diff(nil, existing)
}

var symbols = map[Op]string{Create: "+", Update: "~", Replace: "-/+", Delete: "-", Start: ">", Refresh: "^"}

// derived are spec fields worked out from others; a change in one is never
// the reason to show.
var derived = map[string]bool{"bridge": true, "gateway": true, "machine": true}

// changes returns the names of the settings that differ between two specs.
func changes(desired, existing string) []string {
	var want, have map[string]any
	if json.Unmarshal([]byte(desired), &want) != nil || json.Unmarshal([]byte(existing), &have) != nil {
		return nil
	}
	var out []string
	for k, v := range want {
		if !derived[k] && !reflect.DeepEqual(v, have[k]) {
			out = append(out, k)
		}
	}
	for k := range have {
		if _, ok := want[k]; !ok && !derived[k] {
			out = append(out, k)
		}
	}
	// Named as the spec names them.
	for i, k := range out {
		switch k {
		case "host_bridge":
			out[i] = "bridge"
		case "nics":
			out[i] = "networks"
		}
	}
	sort.Strings(out)
	return out
}

func describe(a Action) string {
	vm := a.Kind() == resource.KindVM
	why := strings.Join(a.Changes, ", ")
	if why == "" {
		why = "rendered differently by this version of spawnah"
	}
	switch a.Op {
	case Create:
		return "create"
	case Update:
		if vm {
			// A VM that stops being ephemeral with a new disk put by for it
			// takes that disk: nothing would change it over afterwards.
			if slices.Contains(a.Changes, "ephemeral") && !a.Desired.VM.Ephemeral {
				return "update: " + why + " (restarts the VM on its disk, or on a new one that was waiting for it)"
			}
			return "update: " + why + " (restarts the VM, disk kept)"
		}
		if a.Kind() == resource.KindContainer {
			return "update: " + why + " (restarts the container)"
		}
		return "update: " + why + " (restarts the network and what is on it)"
	case Replace:
		if a.Desired.VM.Data > 0 {
			return "replace: " + why + " (disk rebuilt, DATA ON IT IS LOST; the data disk is kept)"
		}
		return "replace: " + why + " (disk rebuilt, DATA ON IT IS LOST)"
	case Start:
		if a.Existing != nil && a.Existing.Active {
			return "enable (running, but kept from starting at boot)"
		}
		return "start (stopped)"
	case Refresh:
		return "refresh: " + why + " (a new disk from its next start; nothing is stopped)"
	default:
		if vm {
			return "delete (disk and any data disk removed, DATA ON THEM IS LOST)"
		}
		return "delete"
	}
}

// Render prints a plan and its summary line.
func Render(w io.Writer, actions []Action) {
	if len(actions) == 0 {
		fmt.Fprintln(w, "No changes. The host matches the spec.")
		return
	}
	width := 0
	for _, a := range actions {
		width = max(width, len(a.ID()))
	}
	counts := map[Op]int{}
	for _, a := range actions {
		counts[a.Op]++
		fmt.Fprintf(w, "%4s %-*s  %s\n", symbols[a.Op], width, a.ID(), describe(a))
	}
	var parts []string
	for _, c := range []struct {
		op   Op
		verb string
	}{{Create, "create"}, {Update, "update"}, {Replace, "replace"}, {Refresh, "refresh"}, {Delete, "delete"}, {Start, "start"}} {
		if n := counts[c.op]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d to %s", n, c.verb))
		}
	}
	fmt.Fprintf(w, "\nPlan: %s.\n", strings.Join(parts, ", "))
}
