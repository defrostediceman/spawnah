// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package plan works out what has to change to make the host match the spec.
package plan

import (
	"fmt"
	"io"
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
)

type Action struct {
	Op Op
	// Desired is set for everything except Delete.
	Desired *resource.Resource
	// Existing is set for everything except Create.
	Existing *host.Existing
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
		case d.Kind == resource.KindVM && e.DiskHash != d.DiskHash:
			a = Action{Op: Replace, Desired: d, Existing: e}
		case e.Hash != d.Hash:
			a = Action{Op: Update, Desired: d, Existing: e}
		case !e.Active:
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

var symbols = map[Op]string{Create: "+", Update: "~", Replace: "-/+", Delete: "-", Start: ">"}

func describe(a Action) string {
	vm := a.Kind() == resource.KindVM
	switch a.Op {
	case Create:
		return "create"
	case Update:
		if vm {
			return "update (restarts the vm, disk kept)"
		}
		return "update (restarts the network and the vms on it)"
	case Replace:
		return "replace (disk rebuilt, DATA ON IT IS LOST)"
	case Start:
		return "start (stopped)"
	default:
		if vm {
			return "delete (disk removed, DATA ON IT IS LOST)"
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
	}{{Create, "create"}, {Update, "update"}, {Replace, "replace"}, {Delete, "delete"}, {Start, "start"}} {
		if n := counts[c.op]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d to %s", n, c.verb))
		}
	}
	fmt.Fprintf(w, "\nPlan: %s.\n", strings.Join(parts, ", "))
}
