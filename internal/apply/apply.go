// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package apply carries out a plan: it writes and removes units, builds VM
// disks and drives systemd.
package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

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
	// Base returns the base disk for an image at a size, building it if needed.
	Base func(ctx context.Context, image string, size uint64) (string, error)
	// NetDown removes what a network's daemon may have left behind.
	NetDown func(bridge string) error
	Unit    unit.Options
	// Root is prepended to data paths; empty outside tests.
	Root string
	Logf func(format string, args ...any)
}

func (a *Applier) path(p string) string { return filepath.Join(a.Root, p) }

// Apply carries out the actions in order and stops at the first failure.
// What was done before it stays done; running `up` again continues.
func (a *Applier) Apply(ctx context.Context, actions []plan.Action) error {
	for _, act := range actions {
		a.Logf("%s: %s", act.ID(), verb(act.Op))
		if err := a.one(ctx, act); err != nil {
			return fmt.Errorf("%s: %w", act.ID(), err)
		}
	}
	return nil
}

func verb(op plan.Op) string {
	return map[plan.Op]string{
		plan.Create: "creating", plan.Update: "updating", plan.Replace: "replacing",
		plan.Delete: "deleting", plan.Start: "starting",
	}[op]
}

func (a *Applier) one(ctx context.Context, act plan.Action) error {
	// Before anything is stopped or removed: a VM that could not start again
	// is better left running as it was.
	if act.Desired != nil && act.Desired.Kind == resource.KindVM {
		if err := checkCredentials(act.Desired.VM); err != nil {
			return err
		}
	}
	switch act.Op {
	case plan.Delete:
		return a.remove(ctx, *act.Existing)
	case plan.Start:
		// A VM whose disk has gone, after a replace that failed part-way
		// for instance, gets a new one.
		if act.Desired.Kind == resource.KindVM {
			if err := a.prepareVM(ctx, *act.Desired); err != nil {
				return err
			}
		}
		return a.start(ctx, act.Desired.UnitName(), false)
	case plan.Replace:
		// The new base disk first: if the image cannot be had, the VM and
		// its old disk are left as they were.
		if _, err := a.Base(ctx, act.Desired.VM.Image, act.Desired.VM.Disk); err != nil {
			return err
		}
		if err := a.Systemd.Stop(ctx, act.Desired.UnitName()); err != nil {
			return err
		}
		// The TPM state goes with the disk: keys sealed for the old
		// installation mean nothing to the new one.
		if err := os.RemoveAll(a.path(resource.VMDir(act.Desired.Project, act.Desired.Name))); err != nil {
			return err
		}
	case plan.Create:
		// No unit owned this VM, so neither did anything own what is in its
		// directory: the leavings of a create or delete that failed
		// part-way. Booting a disk found there would run an image the spec
		// may not name.
		if act.Desired.Kind == resource.KindVM {
			if err := os.RemoveAll(a.path(resource.VMDir(act.Desired.Project, act.Desired.Name))); err != nil {
				return err
			}
		}
	}

	r := *act.Desired
	if r.Kind == resource.KindVM {
		if err := a.prepareVM(ctx, r); err != nil {
			return err
		}
	}
	f := unit.Render(r, a.Unit)
	if err := writeFile(f.Path, f.Content, 0o644); err != nil {
		return err
	}
	if err := a.Systemd.DaemonReload(ctx); err != nil {
		return err
	}
	return a.start(ctx, r.UnitName(), true)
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

// checkCredentials finds the spec's credential files. vmspawn reads them at
// each start and does not start without one, which is better said here than
// found in the journal.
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
	return nil
}

// prepareVM makes sure the VM's disk exists and its credential files match
// the spec. An existing disk is never touched.
func (a *Applier) prepareVM(ctx context.Context, r resource.Resource) error {
	dir := a.path(resource.VMDir(r.Project, r.Name))
	disk := filepath.Join(dir, "disk.raw")
	if _, err := os.Stat(disk); errors.Is(err, os.ErrNotExist) {
		// The base disk first: if the image cannot be had, nothing of the
		// VM has been created yet.
		base, err := a.Base(ctx, r.VM.Image, r.VM.Disk)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := image.Clone(base, disk); err != nil {
			return fmt.Errorf("cloning disk: %w", err)
		}
	} else if err != nil {
		return err
	}

	creds := filepath.Join(dir, "creds")
	if err := os.MkdirAll(creds, 0o700); err != nil {
		return err
	}
	want := map[string]string{}
	if r.VM.ConsoleAutologin {
		want[unit.CredConsole] = unit.ConsoleDropIn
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
	for _, name := range []string{unit.CredConsole, unit.CredSysctl, unit.CredSSHKeys, unit.CredHostname} {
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

// remove stops a resource and deletes everything it owns.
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
	if e.Kind == resource.KindVM {
		if err := os.RemoveAll(a.path(resource.VMDir(e.Project, e.Name))); err != nil {
			return err
		}
	} else {
		// The daemon removes its bridge and rules when stopped; this covers
		// one that was killed instead.
		if err := a.NetDown(resource.BridgeName(e.Project, e.Name)); err != nil {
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
	}
	return nil
}

// CleanProject removes a project's data directory. Call it once every
// resource of the project is gone: whatever is left then belongs to nothing,
// such as the directory of a VM whose creation failed part-way.
func (a *Applier) CleanProject(project string) error {
	return os.RemoveAll(a.path(resource.ProjectDir(project)))
}

// writeFile replaces path atomically.
func writeFile(path, content string, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
