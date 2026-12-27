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

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

type Op int

const (
	Create  Op = iota
	Update     // re-render and restart; a VM keeps its disk
	Replace    // VM only: disk is rebuilt, data on it is lost
	Delete
	Start // matches the spec but is not running
	// Refresh is for an ephemeral VM whose image has moved: a new disk is
	// put by for its next start.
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
	// Changes names the settings that differ, for Update and Replace. A Start
	// has one only for a unit that this version writes otherwise.
	Changes []string
	// ImageOnly marks the Update of a container whose image has moved and
	// nothing else: the restart a refresh may do.
	ImageOnly bool
	// ImageFrom and ImageTo are the digests of an image that has moved, where
	// the action takes the resource from one to the other.
	ImageFrom, ImageTo string
	// PortsOnly marks the Update of a guest of which only the published
	// ports have changed: its network takes them up, and nothing restarts. One
	// that is not running is started besides.
	PortsOnly bool
	// UnitOnly marks the Update of a network or VM of which only the unit is
	// written otherwise by this version, in what systemd takes up without a
	// restart.
	UnitOnly bool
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

// Enables reports whether a PortsOnly action also has the guest start at boot
// again: one started by hand is meant not to.
func (a Action) Enables() bool {
	return a.PortsOnly && a.Existing.Active && a.Existing.Disabled && !startedByHand(a.Desired)
}

// Starts reports whether a PortsOnly action also does what Start does. The
// guest may be on its way up and running by then, so it is never restarted.
func (a Action) Starts() bool {
	return a.PortsOnly && !a.Existing.Active && !startedByHand(a.Desired)
}

// Destructive reports whether applying the action loses data.
func (a Action) Destructive() bool {
	return a.Op == Replace || (a.Op == Delete && a.Kind() == resource.KindVM)
}

// Diskless reports whether a replace is of a VM that boots a UKI, and did
// before: it has no disk to lose, only its TPM state and firmware variables.
func (a Action) Diskless() bool {
	if a.Op != Replace || a.Desired == nil || a.Desired.VM == nil || a.Desired.VM.UKI == "" || a.Existing == nil {
		return false
	}
	var was resource.VM
	return json.Unmarshal([]byte(a.Existing.Spec), &was) == nil && was.UKI != ""
}

// Diff returns the actions in apply order: departing VMs, networks, VMs,
// departing networks.
func Diff(desired []resource.Resource, existing []host.Existing) []Action {
	return DiffReplacing(desired, existing, nil)
}

// Asked is the reason a plan gives for replacing a VM that was named to be.
const Asked = "asked for with --replace"

// rebuildAsked says why a moved image costs a VM its disk: the move may be an
// old one, and only the key new.
const rebuildAsked = `upgrade = "rebuild" (why the move replaces the disk, though the guest may already run the new image)`

// rewritten is the change to a unit that Action.UnitOnly is about.
const rewritten = "unit file (as this version of spawnah writes it, with no restart)"

// DiffReplacing is Diff with the named VMs replaced regardless of changes.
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
		if e != nil && slices.Contains(d.SameAs, e.Hash) {
			same := *e
			same.Hash = d.Hash
			e = &same
		}

		kept := e != nil && keepsDisk(d, e)
		dated := false
		if e != nil {
			_, dated = unit.Retext(e.Content, *d)
		}
		var a Action
		switch {
		case e == nil:
			a = Action{Op: Create, Desired: d}
		case d.Kind == resource.KindVM && slices.Contains(replace, d.Name):
			a = Action{Op: Replace, Desired: d, Existing: e, Changes: append([]string{Asked}, changes(d.SpecJSON(), e.Spec)...)}
			if hasMoved(d, e) {
				a.ImageFrom, a.ImageTo = e.ImageDigest, d.ImageDigest
				a.Changes = slices.Insert(a.Changes, 1, moved(d.VM.Image, e.ImageDigest, d.ImageDigest))
			}
		case d.Kind == resource.KindVM && e.DiskHash != d.DiskHash && !kept:
			a = Action{Op: Replace, Desired: d, Existing: e, Changes: changes(d.SpecJSON(), e.Spec)}
		case d.Kind == resource.KindContainer && d.ImageDigest != "" && d.ImageDigest != e.ImageDigest:
			// A container keeps nothing, so a moved or unrecorded image costs
			// only a restart.
			why := moved(d.Container.Image, e.ImageDigest, d.ImageDigest)
			if e.ImageDigest == "" {
				why = "image (what it runs is not on record)"
			}
			a = Action{Op: Update, Desired: d, Existing: e, Changes: append([]string{why}, changes(d.SpecJSON(), e.Spec)...),
				ImageOnly: e.Hash == d.Hash && !e.Edited && !d.PortsDiffer(e.Spec)}
			if e.ImageDigest != "" {
				a.ImageFrom, a.ImageTo = e.ImageDigest, d.ImageDigest
			}
		case hasMoved(d, e) && !d.VM.GuestUpgrades:
			a = Action{Op: Replace, Desired: d, Existing: e, ImageFrom: e.ImageDigest, ImageTo: d.ImageDigest,
				Changes: append([]string{moved(d.VM.Image, e.ImageDigest, d.ImageDigest)}, changes(d.SpecJSON(), e.Spec)...)}
			if d.VM.Ephemeral && e.Hash == d.Hash {
				a.Op = Refresh
				// A refresh writes the unit again without a restart.
				if e.Edited {
					a.Changes = append(a.Changes, "unit file (changed by hand; as spawnah wrote it again from the VM's next start)")
				}
			} else if !d.VM.Ephemeral {
				a.Changes = slices.Insert(a.Changes, 1, rebuildAsked)
			}
		case d.Kind == resource.KindVM && d.VM != nil && d.VM.Ephemeral && d.ImageDigest != "" && e.ImageDigest == "" && e.Hash == d.Hash && e.Active && !e.Edited:
			// A disk built while the image could not be looked up has
			// nothing on record to tell a moved tag by. Only a running VM:
			// a refresh would start one that was stopped on purpose.
			a = Action{Op: Refresh, Desired: d, Existing: e,
				Changes: []string{"image (what its disk was built from is not on record)"}}
			if d.PortsDiffer(e.Spec) {
				a.Changes = append(a.Changes, "ports")
			}
		case e.Hash != d.Hash:
			a = Action{Op: Update, Desired: d, Existing: e, Changes: changes(d.SpecJSON(), e.Spec)}
			if kept {
				a.sayKept()
			}
		case e.Edited:
			// The spec is the same and the unit is not what was written
			// from it: it is written again.
			a = Action{Op: Update, Desired: d, Existing: e, Changes: []string{"unit file (changed by hand since spawnah wrote it)"}}
			if d.PortsDiffer(e.Spec) {
				a.Changes = append(a.Changes, "ports")
			}
		case d.PortsDiffer(e.Spec):
			a = Action{Op: Update, Desired: d, Existing: e, Changes: []string{"ports"}, PortsOnly: true}
			if dated {
				a.Changes = append(a.Changes, rewritten)
			}
		case startedByHand(d) && !dated:
			// Neither stopped nor kept from boot is anything to put right
			// for a VM that is started by hand.
			continue
		case !startedByHand(d) && (!e.Active || e.Disabled):
			a = Action{Op: Start, Desired: d, Existing: e}
			if dated {
				a.Changes = []string{rewritten}
			}
		case dated:
			a = Action{Op: Update, Desired: d, Existing: e, Changes: []string{rewritten}, UnitOnly: true}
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

	// A departing network whose subnet a network being made or changed takes,
	// as one renamed in the spec, goes first: a bridge cannot have a subnet
	// another still has, and the new network would fail at its start for ever.
	// The rest go last, once the VMs are off them.
	var early, late []Action
	for _, a := range netDeletes {
		if subnetTaken(a.Existing, nets) {
			early = append(early, a)
		} else {
			late = append(late, a)
		}
	}
	out := append(vmDeletes, early...)
	out = append(out, nets...)
	out = append(out, vms...)
	return append(out, late...)
}

// keepsDisk reports whether the disk a VM has serves a spec it was not made
// from: only its size and its image's name differ, the size being larger and
// the name now one with the digest the disk was built from, as recorded or as
// the name it had says. A unit with no
// spec on record says neither, and an ephemeral VM has no disk worth keeping.
func keepsDisk(d *resource.Resource, e *host.Existing) bool {
	var was resource.VM
	if d.VM == nil || d.VM.Ephemeral || e.DiskHash == d.DiskHash || json.Unmarshal([]byte(e.Spec), &was) != nil {
		return false
	}
	like := *d.VM
	like.Disk = min(like.Disk, was.Disk)
	built := func(digest string) bool {
		return digest != "" && (digest == e.ImageDigest || digest == pinnedTo(was.Image))
	}
	if digest := pinnedTo(like.Image); built(digest) || digest != "" && built(d.ImageDigest) {
		like.Image = was.Image
	}
	return like.DiskHash() == e.DiskHash
}

// pinnedTo is the digest in an image's name, if it has one.
func pinnedTo(image string) string {
	_, digest, _ := strings.Cut(image, "@")
	return digest
}

// AsksPin reports whether the digest in the VM's image name has to be looked
// up to tell if its disk was built from it: it may be that of an index, and a
// unit records the platform's image under it.
func AsksPin(d *resource.Resource, e *host.Existing) bool {
	if keepsDisk(d, e) || d.VM == nil || pinnedTo(d.VM.Image) == "" || e.ImageDigest == "" {
		return false
	}
	same := *d
	same.ImageDigest = e.ImageDigest
	return keepsDisk(&same, e)
}

// sayKept has the changes of a VM that keeps its disk say why it can.
func (a *Action) sayKept() {
	var was resource.VM
	_ = json.Unmarshal([]byte(a.Existing.Spec), &was) // keepsDisk read it
	for i, c := range a.Changes {
		switch c {
		case "disk":
			a.Changes[i] = fmt.Sprintf("disk (%s to %s)", config.Size(was.Disk), config.Size(a.Desired.VM.Disk))
		case "image":
			a.Changes[i] = "image (pinned to what the disk was built from)"
		}
	}
}

// Moved is a VM's image that has moved since its disk was built, which is
// left to the guest: by itself it is no action.
type Moved struct {
	Name, Image, From, To string
}

// LeftToGuests are the VMs that exist, are not replaced by the actions and are
// left to upgrade themselves to where their image has moved.
func LeftToGuests(desired []resource.Resource, existing []host.Existing, actions []Action) []Moved {
	var out []Moved
	for i := range desired {
		d := &desired[i]
		if d.Kind != resource.KindVM || d.VM == nil || !d.VM.GuestUpgrades ||
			slices.ContainsFunc(actions, func(a Action) bool { return a.Op == Replace && a.ID() == d.ID() }) {
			continue
		}
		for j := range existing {
			if e := &existing[j]; e.ID() == d.ID() && hasMoved(d, e) {
				out = append(out, Moved{d.Name, d.VM.Image, e.ImageDigest, d.ImageDigest})
			}
		}
	}
	return out
}

// String says what has moved, and from where to where.
func (m Moved) String() string {
	return fmt.Sprintf("%s has moved, %s to %s", m.Image, short(m.From), short(m.To))
}

func hasMoved(d *resource.Resource, e *host.Existing) bool {
	return d.ImageDigest != "" && e.ImageDigest != "" && d.ImageDigest != e.ImageDigest
}

func moved(image, from, to string) string {
	return "image (" + Moved{Image: image, From: from, To: to}.String() + ")"
}

// short is enough of a digest to tell it from another.
func short(digest string) string { return digest[:min(len(digest), len("sha256:")+12)] }

func startedByHand(d *resource.Resource) bool {
	return d.VM != nil && d.VM.Manual || d.Container != nil && d.Container.Manual
}

// subnetTaken reports whether a network that exists has a subnet that one of
// the networks the actions make or change would have.
func subnetTaken(e *host.Existing, nets []Action) bool {
	var was resource.Network
	if json.Unmarshal([]byte(e.Spec), &was) != nil || !was.Subnet.IsValid() {
		return false
	}
	return slices.ContainsFunc(nets, func(a Action) bool {
		n := a.Desired.Network
		return n != nil && n.Subnet.IsValid() && n.Subnet.Overlaps(was.Subnet)
	})
}

// DestroyAll returns the actions that remove everything that exists.
func DestroyAll(existing []host.Existing) []Action {
	return Diff(nil, existing)
}

var symbols = map[Op]string{Create: "+", Update: "~", Replace: "-/+", Delete: "-", Start: ">", Refresh: "^"}

// derived are spec fields worked out from others; a change in one is never
// the reason to show. containers is a network's that is no longer set: a unit
// with it is the same network, so its going is no change either.
var derived = map[string]bool{"bridge": true, "gateway": true, "machine": true, "containers": true}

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
	for i, k := range out {
		switch k {
		case "host_bridge":
			out[i] = "bridge"
		case "nics":
			out[i] = "networks"
		case "no_default_route":
			out[i] = "default_route"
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
	also := ""
	if a.Op == Start && len(a.Changes) > 0 {
		also = "; " + why
	}
	switch a.Op {
	case Create:
		return "create"
	case Update:
		if a.UnitOnly {
			return "update: " + why
		}
		if a.PortsOnly {
			if a.Enables() {
				return "update: " + why + " (nothing is restarted; it was kept from starting at boot, and is enabled)"
			}
			if a.Starts() {
				return "update: " + why + " (nothing is restarted; it is not running yet, and is started)"
			}
			return "update: " + why + " (nothing is restarted)"
		}
		if vm {
			// A VM that stops being ephemeral with a new disk put by for it
			// takes that disk: nothing would change it over afterwards.
			if slices.Contains(a.Changes, "ephemeral") && !a.Desired.VM.Ephemeral {
				return "update: " + why + " (restarts the VM on its disk, or on a new one that was waiting for it)"
			}
			if a.Desired.VM != nil && a.Desired.VM.UKI != "" {
				return "update: " + why + " (restarts the VM)"
			}
			return "update: " + why + " (restarts the VM, disk kept)"
		}
		if a.Kind() == resource.KindContainer {
			return "update: " + why + " (restarts the container)"
		}
		return "update: " + why + " (restarts the network and what is on it)"
	case Replace:
		if a.Diskless() {
			return "replace: " + why + " (TPM state and firmware variables made afresh; the data disk is kept)"
		}
		if a.Desired.VM.Data > 0 {
			return "replace: " + why + " (disk rebuilt, DATA ON IT IS LOST; the data disk is kept)"
		}
		return "replace: " + why + " (disk rebuilt, DATA ON IT IS LOST)"
	case Start:
		if a.Existing != nil && a.Existing.Active {
			return "enable (running, but kept from starting at boot)" + also
		}
		return "start (stopped)" + also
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
	RenderLeft(w, actions, nil)
}

// RenderLeft is Render with data disks of VMs that are gone, which go too.
func RenderLeft(w io.Writer, actions []Action, volumes []string) {
	if len(actions) == 0 && len(volumes) == 0 {
		fmt.Fprintln(w, "No changes. The host matches the spec.")
		return
	}
	width := 0
	for _, a := range actions {
		width = max(width, len(a.ID()))
	}
	for _, v := range volumes {
		width = max(width, len(v))
	}
	counts := map[Op]int{}
	for _, a := range actions {
		counts[a.Op]++
		fmt.Fprintf(w, "%4s %-*s  %s\n", symbols[a.Op], width, a.ID(), describe(a))
	}
	for _, v := range volumes {
		counts[Delete]++
		fmt.Fprintf(w, "%4s %-*s  %s\n", symbols[Delete], width, v, "delete (a data disk its VM left, DATA ON IT IS LOST)")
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
