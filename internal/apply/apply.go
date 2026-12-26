// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package apply carries out a plan: it writes and removes units, builds VM
// disks and drives systemd.
package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// Systemd is the part of systemd that applying a plan needs.
type Systemd interface {
	DaemonReload(ctx context.Context) error
	Enable(ctx context.Context, unit string) error
	Disable(ctx context.Context, unit string) error
	Start(ctx context.Context, unit string) error
	// Restart starts the unit if it is not running.
	Restart(ctx context.Context, unit string) error
	Stop(ctx context.Context, unit string) error
}

type Applier struct {
	Systemd Systemd
	// Base returns the base disk a VM's own is cloned from, building it if
	// needed.
	Base func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error)
	// Tree pulls a container's image and returns it unpacked, and the
	// directory the container runs from.
	Tree func(ctx context.Context, image string, mustPull bool) (tree image.Tree, root string, err error)
	// Convert writes a raw copy of the disk file src to dst. format is raw or
	// qcow2, as recorded at import; empty, src is examined to find it.
	Convert func(ctx context.Context, src, format, dst string) error
	// NetDown removes what a network's daemon may have left behind, unless
	// the bridge is labelled another's.
	NetDown func(bridge, owner string) error
	// IsBridge reports an error unless the host has a bridge of that name.
	IsBridge func(name string) error
	// SafeProgram, if set, reports an error unless only root can change the
	// program at path: a credential command is run as root at every start.
	SafeProgram func(path string) error
	// Decrypts, if set, reports an error unless the file decrypts as the
	// credential of that name.
	Decrypts func(ctx context.Context, name, path string) error
	Unit     unit.Options
	// TreeDir is where the unpacked images are.
	TreeDir string
	// CacheDir holds the cached disks and the imported ones.
	CacheDir string
	// Root is prepended to data paths; empty outside tests.
	Root string
	// LeaveStopped keeps a refresh from starting a VM that was stopped on
	// purpose, by down or stop: what a timer runs must not undo that.
	LeaveStopped bool
	// VMSpawn, if set, reports an error unless this host's systemd-vmspawn
	// takes every option the VM's unit would pass.
	VMSpawn func(*resource.VM) error
	Logf    func(format string, args ...any)
	// Failed, if set, is told of each action that fails, by its ID.
	Failed func(id string, err error)
}

func (a *Applier) path(p string) string { return filepath.Join(a.Root, p) }

// Apply carries out the actions in order. Once a VM has failed no network is
// removed: the VM may still be on it.
func (a *Applier) Apply(ctx context.Context, actions []plan.Action) error {
	// What can be found wrong beforehand is, for every action, before the
	// first of them stops or removes anything.
	for _, act := range actions {
		if act.Desired != nil && act.Desired.Kind == resource.KindContainer {
			if err := checkContainer(act.Desired.Container); err != nil {
				return fmt.Errorf("%s: %w", act.ID(), err)
			}
			if err := a.checkEncrypted(ctx, &resource.VM{Credentials: act.Desired.Container.Credentials}); err != nil {
				return fmt.Errorf("%s: %w", act.ID(), err)
			}
			continue
		}
		if act.Desired == nil || act.Desired.Kind != resource.KindVM {
			continue
		}
		if err := checkCredentials(act.Desired.VM); err != nil {
			return fmt.Errorf("%s: %w", act.ID(), err)
		}
		if err := a.checkEncrypted(ctx, act.Desired.VM); err != nil {
			return fmt.Errorf("%s: %w", act.ID(), err)
		}
		if err := a.checkData(act); err != nil {
			return fmt.Errorf("%s: %w", act.ID(), err)
		}
		if d := act.Desired.VM.DiskImport; d != "" && (act.Op == plan.Create || act.Op == plan.Replace) {
			if _, err := image.Find(a.path(a.CacheDir), d); err != nil {
				return fmt.Errorf("%s: %w", act.ID(), err)
			}
		}
		if a.SafeProgram != nil {
			for _, name := range sortedNames(act.Desired.VM.CredentialCommands) {
				if err := a.SafeProgram(act.Desired.VM.CredentialCommands[name][0]); err != nil {
					return fmt.Errorf("%s: credential %q: %w", act.ID(), name, err)
				}
			}
		}
		bridges := []string{act.Desired.VM.HostBridge}
		for _, n := range act.Desired.VM.NICs {
			bridges = append(bridges, n.HostBridge)
		}
		for _, b := range bridges {
			if b == "" {
				continue
			}
			if err := a.IsBridge(b); err != nil {
				return fmt.Errorf("%s: %w", act.ID(), hint.Wrap(err,
					"bridge names a bridge the host already has; spawnah does not make it"))
			}
		}
	}
	var first error
	var failed []string
	for _, act := range actions {
		if len(failed) > 0 && act.Op == plan.Delete && act.Kind() == resource.KindNetwork {
			a.Logf("%s: left in place, as a VM that may still be on it failed", act.ID())
			continue
		}
		if act.Op == plan.Start && act.Existing != nil && act.Existing.Active {
			a.Logf("%s: enabling", act.ID())
		} else {
			a.Logf("%s: %s", act.ID(), verb(act.Op))
		}
		var err error
		if act.Kind() == resource.KindNetwork && act.Op != plan.Delete {
			err = a.oneNetwork(ctx, act)
		} else {
			err = a.one(ctx, act)
		}
		if err == nil {
			continue
		}
		if a.Failed != nil {
			a.Failed(act.ID(), err)
		}
		err = fmt.Errorf("%s: %w", act.ID(), err)
		if first == nil {
			first = err
		}
		failed = append(failed, act.ID())
		if act.Kind() == resource.KindNetwork || act.Op == plan.Delete || ctx.Err() != nil {
			break
		}
		if act.ID() != actions[len(actions)-1].ID() {
			a.Logf("%s: failed, going on with the rest: %v", act.ID(), err)
		}
	}
	if len(failed) > 1 {
		return fmt.Errorf("%d of the plan's actions failed (%s); the first: %w", len(failed), strings.Join(failed, ", "), first)
	}
	return first
}

func verb(op plan.Op) string {
	return map[plan.Op]string{
		plan.Create: "creating", plan.Update: "updating", plan.Replace: "replacing",
		plan.Delete: "deleting", plan.Start: "starting", plan.Refresh: "putting a new disk by",
	}[op]
}

// WritesVMUnit reports whether carrying out the action may write a VM's unit.
func WritesVMUnit(act plan.Action) bool {
	if act.Desired == nil || act.Desired.Kind != resource.KindVM || act.Op == plan.Delete {
		return false
	}
	return act.Op != plan.Start || act.Existing == nil || !act.Existing.Active
}

func (a *Applier) one(ctx context.Context, act plan.Action) (err error) {
	// Set when a new unit that was not taken up could not be taken back: the
	// old disk is then not put under it.
	newUnitLeft := false
	// Refused before anything changes, so the rest go on and no unit is
	// written that would fail at start.
	if a.VMSpawn != nil && WritesVMUnit(act) {
		if err := a.VMSpawn(act.Desired.VM); err != nil {
			return err
		}
	}
	// A replace cut short, by a crash or a kill, left the VM's old disk put
	// by: it is the VM's, whatever is done to it now. One that was running
	// runs again, on it.
	if act.Desired != nil && act.Desired.Kind == resource.KindVM && act.Existing != nil && act.Op != plan.Delete {
		back, err := a.putBack(ctx, act.Desired.Project, act.Desired.Name, true)
		if err != nil {
			return err
		}
		a.dropReplaced(act.Desired.Project, act.Desired.Name)
		// Started as it was, not enabled: one kept from boot stays so.
		if back && act.Existing.Active {
			if err := a.startAgain(ctx, act.Desired.UnitName()); err != nil {
				return err
			}
		}
	}
	switch act.Op {
	case plan.Delete:
		return a.remove(ctx, *act.Existing)
	case plan.Start:
		// A running unit only kept from boot is enabled and otherwise left
		// alone.
		if act.Existing != nil && act.Existing.Active {
			return a.Systemd.Enable(ctx, act.Desired.UnitName())
		}
		if act.Desired.Kind == resource.KindContainer && !a.treeThere(act.Existing.Base) {
			break
		}
		if act.Desired.Kind == resource.KindVM {
			from, digest, err := a.prepareVM(ctx, *act.Desired, act.Desired.ImageDigest != "")
			if err != nil {
				return err
			}
			if from != "" {
				r := *act.Desired
				r.Base = from
				if digest != "" {
					r.ImageDigest = digest
				}
				f := unit.Render(r, a.Unit)
				if err := writeFile(f.Path, f.Content, 0o644); err != nil {
					return err
				}
				if err := a.Systemd.DaemonReload(ctx); err != nil {
					return err
				}
			}
		}
		if err := a.fresh(*act.Desired); err != nil {
			return err
		}
		return a.start(ctx, act.Desired.UnitName(), false)
	case plan.Refresh:
		if err := a.refresh(ctx, *act.Desired); err != nil {
			return err
		}
		// A VM that is running changes over when it next starts by itself.
		if act.Existing.Active || act.Desired.VM.Manual || (a.LeaveStopped && act.Existing.Disabled) {
			return nil
		}
		if err := a.fresh(*act.Desired); err != nil {
			return err
		}
		return a.start(ctx, act.Desired.UnitName(), false)
	case plan.Replace:
		// The new base disk first: if the image cannot be had, the VM and
		// its old disk are left as they were.
		if act.Desired.VM.UKI != "" {
			if _, err := os.Stat(act.Desired.VM.UKI); err != nil {
				return err
			}
		} else if noImage(act.Desired.VM) {
			src, _, err := a.diskSource(act.Desired.VM)
			if err != nil {
				return err
			}
			if _, err := os.Stat(src); err != nil {
				return err
			}
		} else if _, err := a.Base(ctx, act.Desired.VM, act.Desired.ImageDigest != ""); err != nil {
			return err
		}
		// Held from before it is put by until the replace is done, the lock
		// going with the directory when it is renamed: a start from outside
		// spawnah while the replace runs fails, and never puts it back from
		// under the replace.
		dir := a.path(resource.VMDir(act.Desired.Project, act.Desired.Name))
		lock, lerr := os.Open(dir)
		switch {
		case lerr == nil:
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
				return err
			}
		case !errors.Is(lerr, os.ErrNotExist):
			return lerr
		}
		if err := a.Systemd.Stop(ctx, act.Desired.UnitName()); err != nil {
			return err
		}
		// The TPM state goes with the disk: keys sealed for the old
		// installation mean nothing to the new one. All of it is put by
		// until the new VM is in place, and back if it cannot be: a replace
		// that fails loses nothing.
		kept := a.path(replacedDir(act.Desired.Project, act.Desired.Name))
		if err := os.Rename(dir, kept); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		defer func() {
			if err == nil {
				// The new VM is in place: what is left is only space.
				a.dropReplaced(act.Desired.Project, act.Desired.Name)
				return
			}
			if newUnitLeft {
				// Not put under a unit that is not its own; kept, and said.
				if _, serr := os.Stat(kept + ".gone"); serr == nil {
					err = fmt.Errorf("%w (its old disk, TPM state and firmware variables are kept in %s.gone, removed at the VM's next change)", err, kept)
				}
				return
			}
			// Given up at the new unit, which is not there now: the old
			// disk is the VM's again.
			if _, serr := os.Stat(kept); errors.Is(serr, os.ErrNotExist) {
				if rerr := os.Rename(kept+".gone", kept); rerr != nil {
					if !errors.Is(rerr, os.ErrNotExist) {
						err = errors.Join(err, fmt.Errorf("putting back the VM's old disk, kept in %s.gone: %w", kept, rerr))
					}
					return
				}
			}
			back, rerr := a.putBack(context.WithoutCancel(ctx), act.Desired.Project, act.Desired.Name, false)
			if rerr != nil {
				err = errors.Join(err, rerr)
				return
			}
			if !back {
				return
			}
			err = fmt.Errorf("%w (its old disk, TPM state and firmware variables were put back)", err)
			// As it was: running, if it was.
			if act.Existing.Active {
				if serr := a.startAgain(context.WithoutCancel(ctx), act.Desired.UnitName()); serr != nil {
					err = errors.Join(err, serr)
				}
			}
		}()
	case plan.Create:
		// Leftovers of a create, delete or replace that failed part-way: no
		// unit owned them.
		if act.Desired.Kind == resource.KindVM {
			if err := a.removeVMDirs(act.Desired.Project, act.Desired.Name); err != nil {
				return err
			}
		}
	}

	r := *act.Desired
	// The registry's digest from the plan is recorded, not podman's: behind a
	// lagging mirror podman's would read as a move for ever.
	if act.Existing != nil && act.Op == plan.Update && r.Kind == resource.KindVM {
		r.ImageDigest = act.Existing.ImageDigest
	}
	if r.Kind == resource.KindContainer {
		if err := a.prepareContainer(ctx, &r, r.ImageDigest != ""); err != nil {
			return err
		}
		if r.ImageDigest == "" && act.Existing != nil && act.Existing.Base == r.Base {
			r.ImageDigest = act.Existing.ImageDigest
		}
	}
	if r.Kind == resource.KindVM && !r.VM.Ephemeral {
		// A disk put by for an ephemeral VM that is ephemeral no longer has
		// nothing to change it over at a start.
		if _, err := image.TakeNext(a.path(resource.VMDir(r.Project, r.Name))); err != nil {
			return err
		}
	}
	if r.Kind == resource.KindVM {
		// Which cached disk the VM's own came from is recorded likewise: the
		// one just copied, or for a disk that is kept the one on record.
		if act.Existing != nil && !noImage(r.VM) {
			r.Base = act.Existing.Base
		}
		from, digest, err := a.prepareVM(ctx, r, act.Desired.ImageDigest != "")
		if err != nil {
			return err
		}
		if act.Op == plan.Update && act.Existing.DiskHash != r.DiskHash {
			// Before the unit records the size: cut short here, the next
			// run plans the same again.
			if err := growDisk(filepath.Join(a.path(resource.VMDir(r.Project, r.Name)), "disk.raw"), r.VM.Disk); err != nil {
				return fmt.Errorf("growing the disk: %w", err)
			}
		}
		if from != "" {
			// An update builds a disk that had gone from the image as it is.
			r.Base, r.ImageDigest = from, act.Desired.ImageDigest
		}
		if digest != "" {
			r.ImageDigest = digest
		}
	}
	f := unit.Render(r, a.Unit)
	// The unit it replaces is put back if the new one is not taken up, so
	// the next plan finds the change still to make and not done. What runs,
	// if anything, is still the old: a restart that failed has stopped it.
	var was []byte
	if act.Existing != nil {
		var err error
		if was, err = os.ReadFile(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if act.Op == plan.Replace && r.Kind == resource.KindVM {
		// The point of no return, before the new unit: from here what was
		// put by is only ever removed, never put back over the new disk,
		// which is whole. Cut short before the unit is written, the old
		// unit is left with the new disk, and a replace is planned again.
		kept := a.path(replacedDir(r.Project, r.Name))
		if err := os.RemoveAll(kept + ".gone"); err != nil {
			return err
		}
		if err := os.Rename(kept, kept+".gone"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := writeFile(f.Path, f.Content, 0o644); err != nil {
		return err
	}
	// Whether systemd has the new unit: not if its reload failed.
	reloaded := false
	err = a.takeUp(ctx, r, act, &reloaded)
	if err != nil && act.Existing != nil && was == nil {
		newUnitLeft = true
	}
	if err != nil && was != nil {
		if werr := writeFile(f.Path, string(was), 0o644); werr != nil {
			newUnitLeft = true
			return errors.Join(err, fmt.Errorf("putting back the unit it replaces: %w", werr))
		}
		if rerr := a.Systemd.DaemonReload(context.WithoutCancel(ctx)); rerr != nil {
			// systemd still has the new one, if it took it up.
			newUnitLeft = reloaded
			return errors.Join(err, fmt.Errorf("putting back the unit it replaces: %w", rerr))
		}
	}
	return err
}

// startAgain starts a unit that was running, leaving it enabled or not.
func (a *Applier) startAgain(ctx context.Context, name string) error {
	return hint.Wrap(a.Systemd.Start(ctx, name), "see why with: journalctl -e -u %s", name)
}

// takeUp has systemd take up a unit just written, and starts or restarts it.
func (a *Applier) takeUp(ctx context.Context, r resource.Resource, act plan.Action, reloaded *bool) error {
	if err := a.Systemd.DaemonReload(ctx); err != nil {
		return err
	}
	*reloaded = true
	if err := a.fresh(r); err != nil {
		return err
	}
	if r.Kind == resource.KindVM && r.VM.Manual || r.Kind == resource.KindContainer && r.Container.Manual {
		if err := a.Systemd.Disable(ctx, r.UnitName()); err != nil {
			return err
		}
		if act.Existing == nil || !act.Existing.Active {
			return nil
		}
		return hint.Wrap(a.Systemd.Restart(ctx, r.UnitName()), "see why with: journalctl -e -u %s", r.UnitName())
	}
	return a.start(ctx, r.UnitName(), true)
}

// replacedDir is where a VM's directory is put by while it is replaced. A
// VM's name has no ".", so it is no other VM's.
func replacedDir(project, name string) string {
	return resource.VMDir(project, name) + ".replaced"
}

// putBack puts a VM's directory that a replace put by back in place of what
// the replace made, the VM stopped first: a start it was given may still be
// going, and its disk and TPM state are about to be swapped from under it.
// What is put by under that name was put by before any new unit was
// written: the replace renames it at that point.
//
// locked takes the lock on it that vm-run takes, so that the two never put
// it back at once; the replace that holds the lock puts it back unlocked.
func (a *Applier) putBack(ctx context.Context, project, name string, locked bool) (bool, error) {
	kept := a.path(replacedDir(project, name))
	fail := func(err error) error {
		return fmt.Errorf("putting back the VM's old disk, kept in %s: %w", kept, err)
	}
	if locked {
		lock, err := os.Open(kept)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fail(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
			return false, fail(err)
		}
	}
	// Put back by vm-run since it was looked for, or not there at all.
	if _, err := os.Stat(kept); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err := a.Systemd.Stop(ctx, resource.UnitName(project, resource.KindVM, name)); err != nil {
		return false, fail(err)
	}
	if err := restore(a.Root, project, name); err != nil {
		return false, fail(err)
	}
	return true, nil
}

// ErrReplacing is RestoreReplaced's answer while a replace of the VM, or
// spawnah putting back its old disk, is going on.
var ErrReplacing = errors.New("a replace of the VM, or the putting back of its old disk, is going on")

// RestoreReplaced puts a VM's directory that a replace cut short put by back
// in place of what it made, under root; the VM must not be running. A VM's
// unit does it before each start, so no VM runs on a disk with its old one
// put by beside it, to be put back over it at some later change. While a
// replace runs it answers ErrReplacing and the start fails; systemd's
// Restart=, or the replace itself, starts the VM after.
func RestoreReplaced(root, project, name string) (bool, error) {
	lock, err := os.Open(filepath.Join(root, replacedDir(project, name)))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a descriptor fits an int
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, ErrReplacing
		}
		return false, err
	}
	// Put back, or past its point of no return, since it was opened.
	if _, err := os.Stat(filepath.Join(root, replacedDir(project, name))); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return true, restore(root, project, name)
}

func restore(root, project, name string) error {
	dir := filepath.Join(root, resource.VMDir(project, name))
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(filepath.Join(root, replacedDir(project, name)), dir)
}

// dropReplaced removes what a replace left past its point of no return: only
// space.
func (a *Applier) dropReplaced(project, name string) {
	gone := a.path(replacedDir(project, name)) + ".gone"
	if err := os.RemoveAll(gone); err != nil {
		a.Logf("vm.%s: removing the old disk, kept in %s: %v", name, gone, err)
	}
}

// removeVMDirs removes a VM's directory, and what a replace put by.
func (a *Applier) removeVMDirs(project, name string) error {
	kept := a.path(replacedDir(project, name))
	return errors.Join(os.RemoveAll(a.path(resource.VMDir(project, name))), os.RemoveAll(kept), os.RemoveAll(kept+".gone"))
}

func (a *Applier) treeThere(name string) bool {
	if name == "" {
		return false
	}
	note, err := os.ReadFile(a.path(filepath.Join(a.TreeDir, name, "image.json")))
	return err == nil && json.Valid(note)
}

// refresh puts a disk of the image as it is now beside an ephemeral VM's, for
// vm-run to take at its next start.
func (a *Applier) refresh(ctx context.Context, r resource.Resource) error {
	base, err := a.Base(ctx, r.VM, true)
	if err != nil {
		return err
	}
	next := a.path(resource.NextDisk(r.Project, r.Name))
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := image.Clone(base, next); err != nil {
		return fmt.Errorf("cloning disk: %w", err)
	}
	r.Base = image.Name(base)
	if image.IsLocal(r.VM.Image) {
		if d := image.BuiltFrom(base); d != "" {
			r.ImageDigest = d
		}
	}
	f := unit.Render(r, a.Unit)
	if err := writeFile(f.Path, f.Content, 0o644); err != nil {
		return err
	}
	// The unit differs only in what it records; reloading restarts nothing.
	return a.Systemd.DaemonReload(ctx)
}

// fresh clears a VM's trouble before a start that was asked for, so it tries at
// once.
func (a *Applier) fresh(r resource.Resource) error {
	if r.Kind != resource.KindVM {
		return nil
	}
	return a.ClearTrouble(r.Project, r.Name)
}

func (a *Applier) start(ctx context.Context, name string, restart bool) error {
	if err := a.Systemd.Enable(ctx, name); err != nil {
		return err
	}
	var err error
	if restart {
		err = a.Systemd.Restart(ctx, name)
	} else {
		err = a.Systemd.Start(ctx, name)
	}
	return hint.Wrap(err, "see why with: journalctl -e -u %s", name)
}

func checkContainer(ct *resource.Container) error {
	for _, b := range ct.Binds {
		host, _, _ := strings.Cut(b, ":")
		if _, err := os.Stat(host); err != nil {
			return hint.New(fmt.Sprintf("binds: %s is not there", host), "create it, owned by the user the program runs as in the container")
		}
	}
	if hl := ct.HostLink; hl != nil && hl.Kind == "interface" {
		if why := nicInUse(hl.Parent); why != "" {
			return hint.New(fmt.Sprintf("interface %s: %s, and the container would take it from the host", hl.Parent, why),
				"give the container a macvlan or ipvlan on it instead, or a NIC the host does not use")
		}
	}
	if ct.OwnNetwork() && !ct.Isolated {
		if _, err := os.Stat(uplinkResolvConf); err != nil {
			return hint.New(fmt.Sprintf("%s is not there, which a container with a network of its own takes its DNS servers from", uplinkResolvConf),
				"run systemd-resolved on the host, or leave its networks out to share the host's network")
		}
	}
	return checkCredentials(&resource.VM{Credentials: ct.Credentials})
}

func (a *Applier) prepareContainer(ctx context.Context, r *resource.Resource, mustPull bool) error {
	ct := *r.Container
	tree, root, err := a.Tree(ctx, ct.Image, mustPull)
	if err != nil {
		return err
	}
	run, err := ct.Resolve(root, tree.Config)
	if err != nil {
		return fmt.Errorf("%s: %w", ct.Image, err)
	}
	// nspawn looks the user up inside the container with its getent, a
	// number included, and does not start without one.
	if run.User != "" && run.User != "root" {
		found := false
		for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
			found = found || inRoot(root, dir+"/getent")
		}
		if !found {
			from := "the image's user"
			if ct.User != "" {
				from = "user"
			}
			return hint.New(fmt.Sprintf("%s %s: %s has no getent, which nspawn needs to look a user up", from, run.User, ct.Image),
				`set user = "root": root in the container is an unprivileged user on the host; or have the program change user itself`)
		}
	}
	ct.Run = run
	r.Container = &ct
	r.Base = tree.Name
	if image.IsLocal(ct.Image) && tree.Digest != "" {
		r.ImageDigest = tree.Digest
	}
	return nil
}

// inRoot reports whether path exists in the container's root, following links
// as they would resolve inside it.
func inRoot(root, path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	cur := "/"
	for hops := 0; len(parts) > 0; {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(filepath.Join(root, next))
		if err != nil {
			return false
		}
		if info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return false
		}
		link, err := os.Readlink(filepath.Join(root, next))
		if err != nil {
			return false
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(cur, link)
		}
		parts = append(strings.Split(strings.Trim(filepath.Clean(link), "/"), "/"), parts...)
		cur = "/"
	}
	return true
}

// nicInUse says why the host needs the NIC. It is a variable so a test can
// stand in for the host.
var nicInUse = ctnet.HostNICHeld

var uplinkResolvConf = "/run/systemd/resolve/resolv.conf"

func checkCredentials(v *resource.VM) error {
	names := make([]string, 0, len(v.Credentials))
	for name := range v.Credentials {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		path := v.Credentials[name]
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return hint.Wrap(fmt.Errorf("credential %q: %s is not a file that is there", name, path),
				"create it, or take the credential out of the spec")
		}
	}
	for _, name := range sortedNames(v.Secrets) {
		if info, err := os.Stat(v.Secrets[name]); err != nil || !info.Mode().IsRegular() {
			return hint.Wrap(fmt.Errorf("secret %q: %s is not a file that is there", name, v.Secrets[name]),
				"make it with: (umask 077; systemd-creds encrypt --name=%s --tpm2-pcrs= - %s)", name, v.Secrets[name])
		}
	}
	if len(v.Files) > 0 {
		if _, err := unit.TmpfilesLines(v.Files); err != nil {
			return err
		}
	}
	// A command that is not there fails the VM's every start; said here, it
	// is said before the VM that runs now is stopped.
	for _, name := range sortedNames(v.CredentialCommands) {
		prog := v.CredentialCommands[name][0]
		if info, err := os.Stat(prog); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return hint.Wrap(fmt.Errorf("credential %q: %s is not a program that can be run", name, prog),
				"check the path in inject.credential_commands")
		}
	}
	return nil
}

func (a *Applier) checkEncrypted(ctx context.Context, v *resource.VM) error {
	if a.Decrypts == nil {
		return nil
	}
	files := map[string]string{}
	for name, path := range v.Secrets {
		files[name] = path
	}
	for name, path := range v.Credentials {
		if resource.Encrypted(path) {
			files[name] = path
		}
	}
	for _, name := range sortedNames(files) {
		if err := a.Decrypts(ctx, name, files[name]); err != nil {
			return hint.Wrap(fmt.Errorf("%s does not decrypt as %q: %w", files[name], name, err),
				"encrypt it on this host under that name: (umask 077; systemd-creds encrypt --name=%s --tpm2-pcrs= - %s)", name, files[name])
		}
	}
	return nil
}

func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (a *Applier) prepareVM(ctx context.Context, r resource.Resource, lookedUp bool) (from, digest string, err error) {
	dir := a.path(resource.VMDir(r.Project, r.Name))
	if r.VM.UKI != "" {
		// No disk: the UKI is read where it is at every start.
		if err := os.MkdirAll(unit.UKIRoot(dir), 0o700); err != nil {
			return "", "", err
		}
		return "", "", a.prepareFiles(r, dir)
	}
	disk := filepath.Join(dir, "disk.raw")
	if _, err := os.Stat(disk); errors.Is(err, os.ErrNotExist) && noImage(r.VM) {
		src, format, err := a.diskSource(r.VM)
		if err != nil {
			return "", "", err
		}
		if err := a.copyDisk(ctx, src, format, r.VM.Disk, dir, disk); err != nil {
			return "", "", fmt.Errorf("copying %s: %w", src, err)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// The base disk first: if the image cannot be had, nothing of the
		// VM has been created yet.
		base, err := a.Base(ctx, r.VM, lookedUp)
		if err != nil {
			return "", "", err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", err
		}
		if err := image.Clone(base, disk); err != nil {
			return "", "", fmt.Errorf("cloning disk: %w", err)
		}
		from = image.Name(base)
		if image.IsLocal(r.VM.Image) {
			digest = image.BuiltFrom(base)
		}
	} else if err != nil {
		return "", "", err
	}
	return from, digest, a.prepareFiles(r, dir)
}

// growDisk makes a VM's disk at least size bytes. One that is larger, as a
// copy of a larger file is, is left so.
func growDisk(disk string, size uint64) error {
	f, err := os.OpenFile(disk, os.O_RDWR, 0) //nolint:gosec // built from validated names
	if err != nil {
		return err
	}
	defer f.Close()
	// To the end, not Stat: it may be a link to a block device.
	have, err := f.Seek(0, io.SeekEnd)
	if err != nil || uint64(have) >= size { //nolint:gosec // a size is never negative
		return err
	}
	if err := f.Truncate(int64(size)); err != nil { //nolint:gosec // one too large comes out negative, which is refused
		return err
	}
	return f.Sync()
}

func noImage(v *resource.VM) bool { return v.DiskFrom != "" || v.DiskImport != "" || v.UKI != "" }

// diskSource is the file a VM with no image has its disk copied from, and
// for an import the format recorded when it was taken in.
func (a *Applier) diskSource(v *resource.VM) (src, format string, err error) {
	if v.DiskImport == "" {
		return v.DiskFrom, "", nil
	}
	i, err := image.Find(a.path(a.CacheDir), v.DiskImport)
	return i.Path, i.Format, err
}

func (a *Applier) copyDisk(ctx context.Context, src, format string, size uint64, dir, disk string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := disk + ".tmp"
	_ = os.Remove(tmp)
	if err := a.Convert(ctx, src, format, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	info, err := os.Stat(tmp)
	if err == nil && uint64(info.Size()) < size { //nolint:gosec // a size is never negative
		err = os.Truncate(tmp, int64(size)) //nolint:gosec // config bounds it
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		// qemu-img leaves it to the kernel when: a crash must not leave a
		// disk in place with half its data.
		err = syncFile(tmp)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, disk)
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // built from validated names
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (a *Applier) prepareFiles(r resource.Resource, dir string) error {
	if err := a.prepareData(r); err != nil {
		return err
	}

	// Variables copied from another key file are no longer the VM's.
	old, err := filepath.Glob(filepath.Join(dir, unit.OwnVars("*")))
	if err != nil {
		return err
	}
	for _, path := range old {
		if filepath.Base(path) == unit.OwnVars(r.VM.SecureBootVarsSum) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	creds := filepath.Join(dir, "creds")
	if err := os.MkdirAll(creds, 0o700); err != nil {
		return err
	}
	want := map[string]string{}
	if r.VM.ConsoleAutologin {
		want[unit.ConsoleCred(r.VM, runtime.GOARCH)] = unit.ConsoleDropIn
	}
	if r.VM.RebootOnPanic {
		want[unit.CredSysctl] = unit.PanicSysctl
	}
	if len(r.VM.RootSSHKeys) > 0 {
		want[unit.CredSSHKeys] = strings.Join(r.VM.RootSSHKeys, "\n") + "\n"
	}
	if r.VM.Hostname != "" {
		// No trailing newline: systemd rejects the hostname with one.
		want[unit.CredHostname] = r.VM.Hostname
	}
	// inject.files are written by vm-run at each start; what an earlier
	// one wrote goes once the spec has none.
	if len(r.VM.Files) == 0 {
		if err := os.Remove(filepath.Join(creds, unit.CredTmpfiles)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, name := range []string{unit.CredConsole, unit.CredSerialConsole, unit.CredSysctl, unit.CredSSHKeys, unit.CredHostname} {
		path := filepath.Join(creds, name)
		content, ok := want[name]
		if !ok {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := writeFile(path, content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (a *Applier) prepareData(r resource.Resource) error {
	if r.VM.Data == 0 {
		return nil
	}
	path := a.path(resource.DataPath(r.Project, r.Name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // built from validated names
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if have := uint64(info.Size()); have < r.VM.Data { //nolint:gosec // a file's size is not negative
		if err := f.Truncate(int64(r.VM.Data)); err != nil { //nolint:gosec // config bounds the size
			return err
		}
	}
	record := a.path(resource.DataRecord(r.Project, r.Name))
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return err
	}
	return writeFile(record, "", 0o600)
}

func (a *Applier) checkData(act plan.Action) error {
	r := *act.Desired
	if r.VM.Data == 0 {
		return nil
	}
	path := a.path(resource.DataPath(r.Project, r.Name))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Most likely unmounted storage: an empty disk made in its place would
		// be formatted and used by the guest.
		_, merr := os.Stat(a.path(resource.DataRecord(r.Project, r.Name)))
		var had resource.VM
		if act.Existing != nil && json.Unmarshal([]byte(act.Existing.Spec), &had) != nil {
			had = resource.VM{}
		}
		if merr == nil || had.Data > 0 {
			return hint.Wrap(fmt.Errorf("the data disk %s is not there, and the VM had one", path),
				"if what holds it is not mounted, mount it; to give the VM a new, empty disk instead: (umask 077; truncate -s %d %s)", r.VM.Data, path)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return hint.Wrap(fmt.Errorf("%s is where the data disk goes and is not a plain file", path),
			"move it out of the way")
	}
	if have := uint64(info.Size()); have > r.VM.Data { //nolint:gosec // a file's size is not negative
		return hint.Wrap(fmt.Errorf("the data disk is %s and the spec asks for %s: a disk is never shrunk",
			config.Size(have), config.Size(r.VM.Data)),
			"set data to the size it has; or to start a new one, remove it and: (umask 077; truncate -s %d %s)", r.VM.Data, path)
	}
	return nil
}

// removeData deletes a VM's data disk, whether or not the VM's spec still
// asked for one: a disk the spec dropped is kept only as long as the VM.
func (a *Applier) removeData(project, vm string) error {
	for _, path := range []string{resource.DataPath(project, vm), resource.DataRecord(project, vm)} {
		if err := os.Remove(a.path(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (a *Applier) remove(ctx context.Context, e host.Existing) error {
	name := e.UnitName()
	if err := a.Systemd.Stop(ctx, name); err != nil {
		return err
	}
	if err := a.Systemd.Disable(ctx, name); err != nil {
		return err
	}
	// The unit goes last: while it exists the resource is still found, so a
	// removal that fails part-way is finished by the next run.
	switch e.Kind {
	case resource.KindContainer:
		// A container owns nothing but its unit: its root and its binds
		// are the host's.
	case resource.KindVM:
		if err := a.removeVMDirs(e.Project, e.Name); err != nil {
			return err
		}
		if err := a.removeData(e.Project, e.Name); err != nil {
			return err
		}
	default:
		// The daemon removes its bridge and rules when stopped; this covers
		// one that was killed instead.
		if err := a.NetDown(resource.BridgeName(e.Project, e.Name), resource.BridgeOwner(e.Project, e.Name)); err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Dir(a.path(resource.LeaseFile(e.Project, e.Name)))); err != nil {
			return err
		}
	}
	if err := os.Remove(e.UnitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return a.Systemd.DaemonReload(ctx)
}

// Down stops and disables everything that exists, VMs before the networks
// they are on, and keeps units, disks and leases for the next `up`.
func (a *Applier) Down(ctx context.Context, existing []host.Existing) error {
	for _, act := range plan.DestroyAll(existing) {
		name := act.Existing.UnitName()
		a.Logf("%s: stopping", act.ID())
		if err := a.Systemd.Stop(ctx, name); err != nil {
			return fmt.Errorf("%s: %w", act.ID(), err)
		}
		if err := a.Systemd.Disable(ctx, name); err != nil {
			return fmt.Errorf("%s: %w", act.ID(), err)
		}
		if act.Existing.Kind == resource.KindVM {
			if err := a.ClearTrouble(act.Existing.Project, act.Existing.Name); err != nil {
				return fmt.Errorf("%s: %w", act.ID(), err)
			}
		}
	}
	return nil
}

// Missing says what of a VM's or container's that up made is no longer
// there for it to start from: a VM's disk, or a container's unpacked image.
func (a *Applier) Missing(x host.Existing) string {
	switch x.Kind {
	case resource.KindVM:
		// A UKI is not something up makes; vmspawn names one that has gone.
		var spec resource.VM
		if json.Unmarshal([]byte(x.Spec), &spec) == nil && spec.UKI != "" {
			return ""
		}
		if _, err := os.Stat(a.path(filepath.Join(resource.VMDir(x.Project, x.Name), "disk.raw"))); errors.Is(err, os.ErrNotExist) {
			return "its disk"
		}
	case resource.KindContainer:
		if !a.treeThere(x.Base) {
			return "its unpacked image"
		}
	}
	return ""
}

// ClearTrouble forgets that a VM was in trouble, so that its next start is
// not held back for it.
func (a *Applier) ClearTrouble(project, name string) error {
	if err := os.Remove(a.path(resource.TroubleFile(project, name))); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// CleanProject removes a project's data directory, and the data disks of VMs
// that are gone that were named: one put there since is not removed unasked.
func (a *Applier) CleanProject(project string, volumes []string) error {
	for _, v := range volumes {
		if err := os.Remove(a.path(v)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.RemoveAll(a.path(resource.ProjectDir(project)))
}

// DataVolumes returns the files behind the project's data disks, those of VMs
// that are gone included, as host paths.
func (a *Applier) DataVolumes(project string) ([]string, error) {
	// Data disks are kept outside the project's directory. A project's name has
	// no "-", so the pattern matches no other project's.
	found, err := filepath.Glob(a.path(resource.DataPath(project, "*")))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(found))
	for _, f := range found {
		rel, err := filepath.Rel(a.path("/"), f)
		if err != nil {
			return nil, err
		}
		out = append(out, "/"+rel)
	}
	return out, nil
}

func writeFile(path, content string, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), mode); err != nil { //nolint:gosec // paths spawnah builds from validated names
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// bridgeName is resource.BridgeName; tests make names clash with it.
var bridgeName = resource.BridgeName

// oneNetwork applies an action that writes or starts a network's unit, once
// no other network's bridge has its name. The check and the write are one
// at a time on the host: two of the API's clients apply at once.
func (a *Applier) oneNetwork(ctx context.Context, act plan.Action) error {
	lock := a.path("/run/spawnah/.bridges.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil { //nolint:gosec // as the console sockets' directory
		return err
	}
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a fixed path
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
		return err
	}
	if err := a.bridgeFree(act.Desired); err != nil {
		return err
	}
	return a.one(ctx, act)
}

// bridgeFree refuses a network whose bridge name is another network's: the
// name is a short hash, and a client of the API picks its networks' names.
// The bridge's label catches the same at run time, but not on a bridge an
// older spawnah made, which has none. It names nothing of the other's, which
// may be another client's.
func (a *Applier) bridgeFree(r *resource.Resource) error {
	nets, err := host.DiscoverNetworks(a.Unit.UnitDir)
	if err != nil {
		return err
	}
	want := bridgeName(r.Project, r.Name)
	for _, n := range nets {
		if (n.Project != r.Project || n.Name != r.Name) && bridgeName(n.Project, n.Name) == want {
			return hint.New(fmt.Sprintf("%s: its bridge's name, %s, is another network's on this host", r.ID(), want),
				"give the network another name")
		}
	}
	return nil
}
