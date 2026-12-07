// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package apply carries out a plan: it writes and removes units, builds VM
// disks and drives systemd.
package apply

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/vishvananda/netlink"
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
	// mustPull is set when the plan saw what the registry holds for the
	// image: the pull then has to reach the registry, and a copy of the image
	// that happens to be on the host is not enough.
	Base func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error)
	// Tree pulls a container's image and returns it unpacked, and the
	// directory the container runs from. mustPull is as for Base.
	Tree func(ctx context.Context, image string, mustPull bool) (tree image.Tree, root string, err error)
	// Convert writes a raw copy of the disk file src, raw or qcow2, to dst.
	Convert func(ctx context.Context, src, dst string) error
	// NetDown removes what a network's daemon may have left behind.
	NetDown func(bridge string) error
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
	// Root is prepended to data paths; empty outside tests.
	Root string
	// LeaveStopped keeps a refresh from starting a VM that was stopped on
	// purpose, by down or stop: what a timer runs must not undo that.
	LeaveStopped bool
	Logf         func(format string, args ...any)
}

func (a *Applier) path(p string) string { return filepath.Join(a.Root, p) }

// Apply carries out the actions in order. A VM that cannot be made or started
// does not stop the VMs after it: one that depends on it is only ordered
// after it, and one with a credential command that fails is tried again by its unit in
// any case. Anything else that fails stops the rest, which may depend on
// it: a network its VMs need, or a VM that could not be deleted and is still
// on its network. And once any VM has failed no network is removed: the VM
// may be running as it was, on the network the plan meant to take away after
// moving it. What was done stays done; running `up` again continues.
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
		err := a.one(ctx, act)
		if err == nil {
			continue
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

func (a *Applier) one(ctx context.Context, act plan.Action) error {
	switch act.Op {
	case plan.Delete:
		return a.remove(ctx, *act.Existing)
	case plan.Start:
		// A unit that is running and only kept from starting at boot is
		// enabled and otherwise left alone: nothing of a running VM's is
		// written again, and what systemd remembers of it is kept.
		if act.Existing != nil && act.Existing.Active {
			return a.Systemd.Enable(ctx, act.Desired.UnitName())
		}
		// A container whose unpacked image has gone is given it again, and
		// its unit is written as for an update.
		if act.Desired.Kind == resource.KindContainer && !a.treeThere(act.Existing.Base) {
			break
		}
		// A VM whose disk has gone, after a replace that failed part-way
		// for instance, gets a new one.
		if act.Desired.Kind == resource.KindVM {
			from, digest, err := a.prepareVM(ctx, *act.Desired, act.Desired.ImageDigest != "")
			if err != nil {
				return err
			}
			// A new disk is a new record of what it was made from; the unit
			// is otherwise as it was, so nothing needs restarting for it.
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
		// One that is not is started, as a plan with nothing else in it for
		// the VM would have started it, unless it is one started by hand.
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
		if from := act.Desired.VM.DiskFrom; from != "" {
			if _, err := os.Stat(from); err != nil {
				return err
			}
		} else if _, err := a.Base(ctx, act.Desired.VM, act.Desired.ImageDigest != ""); err != nil {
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
		// may not name. A data disk left under the VM's name is another
		// matter and is taken up again: it holds what was meant to outlast
		// everything else, a lost unit included.
		if act.Desired.Kind == resource.KindVM {
			if err := os.RemoveAll(a.path(resource.VMDir(act.Desired.Project, act.Desired.Name))); err != nil {
				return err
			}
		}
	}

	r := *act.Desired
	// The unit records the image its disk was built from. A disk that is
	// kept is still built from the one recorded before. For a new disk it is
	// what the registry said when the plan was made, not what podman then
	// pulled: the two differ if the tag moves in between, or podman pulls
	// through a mirror that lags, and the plan compares like with like. The
	// cost is one more replace after such a move; recording podman's answer
	// would replace for ever behind a mirror.
	//
	// A container's image is pulled again for every change, and it records
	// what the registry said, likewise: behind a mirror that lags that is
	// not what it runs until the mirror catches up, at its next change. If
	// the registry could not be asked, what was on record is kept while it
	// runs the same image as before.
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
		// nothing to change it over at a start. It is taken now: until this
		// moment the VM kept nothing on its old disk, and the unit already
		// records the new one.
		if _, err := image.TakeNext(a.path(resource.VMDir(r.Project, r.Name))); err != nil {
			return err
		}
	}
	if r.Kind == resource.KindVM {
		// Which cached disk the VM's own came from is recorded likewise: the
		// one just copied, or for a disk that is kept the one on record.
		// A VM whose disk is a copy of a file came from no cached disk.
		if act.Existing != nil && r.VM.DiskFrom == "" {
			r.Base = act.Existing.Base
		}
		from, digest, err := a.prepareVM(ctx, r, act.Desired.ImageDigest != "")
		if err != nil {
			return err
		}
		if from != "" {
			r.Base = from
		}
		if digest != "" {
			r.ImageDigest = digest
		}
	}
	f := unit.Render(r, a.Unit)
	if err := writeFile(f.Path, f.Content, 0o644); err != nil {
		return err
	}
	if err := a.Systemd.DaemonReload(ctx); err != nil {
		return err
	}
	if err := a.fresh(r); err != nil {
		return err
	}
	if r.Kind == resource.KindVM && r.VM.Manual || r.Kind == resource.KindContainer && r.Container.Manual {
		// Kept from boot, and running again only if it was running.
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

// treeThere reports whether the unpacked image a container's unit records is
// still there.
func (a *Applier) treeThere(name string) bool {
	if name == "" {
		return false
	}
	note, err := os.ReadFile(a.path(filepath.Join(a.TreeDir, name, "image.json")))
	return err == nil && json.Valid(note)
}

// refresh puts a disk of the image as it now is beside an ephemeral VM's own,
// for vm-run to change over to at the VM's next start, and records it as the
// VM's. The VM is not touched: it finishes what it is doing on the disk it
// has.
func (a *Applier) refresh(ctx context.Context, r resource.Resource) error {
	base, err := a.Base(ctx, r.VM, true)
	if err != nil {
		return err
	}
	next := a.path(resource.NextDisk(r.Project, r.Name))
	// One put by earlier and never taken up is superseded.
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

// fresh forgets what trouble a VM was in, just before a start that is asked
// for: that start tries at once and says at once if it fails, and one that
// is already waiting its turn sees the note go and stops waiting.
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

// checkContainer finds what a container needs on the host: the host's side
// of each bind and its credential files. nspawn would not start without one,
// which is better said here than found in the journal. What it needs of its
// image is checked once the image is unpacked: see prepareContainer.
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

// prepareContainer pulls and unpacks the container's image, and settles how
// it is run from it, in a copy of r's container.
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
	// One built on this host records what it runs, as for a VM's disk.
	if image.IsLocal(ct.Image) && tree.Digest != "" {
		r.ImageDigest = tree.Digest
	}
	return nil
}

// inRoot reports whether path is there inside the container's root, its
// symbolic links followed as they would be inside: an absolute one from the
// root, not from the host's.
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

// nicInUse says why the host needs the NIC: it is a port of a bridge, or the
// host's default route goes through it. Empty when neither, or when it is
// not on the host now, which a container that has it already is.
var nicInUse = func(name string) string {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return ""
	}
	if link.Attrs().MasterIndex != 0 {
		return "it is a port of a bridge or a bond of the host's"
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_ALL)
	if err != nil {
		return ""
	}
	for _, r := range routes {
		if r.Dst == nil || r.Dst.IP.IsUnspecified() && isZero(r.Dst.Mask) {
			return "the host's default route goes through it"
		}
	}
	return ""
}

func isZero(mask net.IPMask) bool {
	for _, b := range mask {
		if b != 0 {
			return false
		}
	}
	return true
}

// uplinkResolvConf lists the DNS servers systemd-resolved itself uses.
var uplinkResolvConf = "/run/systemd/resolve/resolv.conf"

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
	for _, name := range sortedNames(v.Secrets) {
		if info, err := os.Stat(v.Secrets[name]); err != nil || !info.Mode().IsRegular() {
			return hint.Wrap(fmt.Errorf("secret %q: %s is not a file that is there", name, v.Secrets[name]),
				"make it with: (umask 077; systemd-creds encrypt --name=%s --tpm2-pcrs= - %s)", name, v.Secrets[name])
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

// checkEncrypted has systemd-creds decrypt each of the VM's encrypted files,
// as systemd will at the VM's start. One that does not decrypt, or was
// encrypted under another name, would stop the VM from starting at all; it
// is found here, before the VM that runs now is stopped.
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

// prepareVM makes sure the VM's disk exists and its credential files match
// the spec. An existing disk is never touched.
//
// It returns the name of the cached disk a new disk was copied from, and
// nothing when the VM's disk was already there.
//
// It also gives the digest of the image the new disk was built from, for one
// built on this host: there it is what podman has, which is what a plan asks
// of it too, so it is what the unit records, and an image built again between
// the plan and now is not taken for one that will move again.
func (a *Applier) prepareVM(ctx context.Context, r resource.Resource, lookedUp bool) (from, digest string, err error) {
	dir := a.path(resource.VMDir(r.Project, r.Name))
	disk := filepath.Join(dir, "disk.raw")
	if _, err := os.Stat(disk); errors.Is(err, os.ErrNotExist) && r.VM.DiskFrom != "" {
		if err := a.copyDisk(ctx, r.VM, dir, disk); err != nil {
			return "", "", fmt.Errorf("copying %s: %w", r.VM.DiskFrom, err)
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

// copyDisk makes a VM's disk a raw copy of its disk file, grown to the size
// the spec gives if the file is smaller. Like a clone, it appears only once
// it is whole.
func (a *Applier) copyDisk(ctx context.Context, v *resource.VM, dir, disk string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := disk + ".tmp"
	_ = os.Remove(tmp)
	if err := a.Convert(ctx, v.DiskFrom, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	info, err := os.Stat(tmp)
	if err == nil && uint64(info.Size()) < v.Disk { //nolint:gosec // a size is never negative
		err = os.Truncate(tmp, int64(v.Disk)) //nolint:gosec // config bounds it
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, disk)
}

// prepareFiles is the part of prepareVM that is done at every apply.
func (a *Applier) prepareFiles(r resource.Resource, dir string) error {
	if err := a.prepareData(r); err != nil {
		return err
	}

	// Firmware variables that began as a copy of another file of keys are
	// not the VM's any more: the unit names the ones that began from the
	// file the spec has now.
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
	if len(r.VM.Files) > 0 {
		lines, err := tmpfilesLines(r.VM.Files)
		if err != nil {
			return err
		}
		want[unit.CredTmpfiles] = lines
	}
	for _, name := range []string{unit.CredConsole, unit.CredSysctl, unit.CredSSHKeys, unit.CredHostname, unit.CredTmpfiles} {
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

// tmpfilesLines are systemd-tmpfiles' lines that write each of a VM's
// inject.files at boot, over what is there, its content in base64: f+~.
// Each host file is read again here, and must hold what the plan saw.
func tmpfilesLines(files []resource.File) (string, error) {
	var b strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f.From)
		if err != nil {
			return "", fmt.Errorf("inject.files: %s: %w", f.Path, err)
		}
		if sum := sha256.Sum256(data); fmt.Sprintf("%x", sum[:8]) != f.Sum {
			return "", hint.New(fmt.Sprintf("inject.files: %s: %s changed since the plan was made", f.Path, f.From), "run spawnah up again")
		}
		fmt.Fprintf(&b, "f+~ %s %04o root root - %s\n", f.Path, f.Mode, base64.StdEncoding.EncodeToString(data))
	}
	return b.String(), nil
}

// prepareData makes sure the VM's data disk exists at the size the spec
// gives. It is made empty: the guest formats it. A disk that exists is only
// ever grown, and one the spec no longer asks for is left where it is until
// the VM is deleted, so taking `data` out of a spec loses nothing. checkData
// has passed what is at the path.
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
	// The record that the VM has a data disk: see checkData. It is in the
	// project's own directory, so that it is there when the disk's is not.
	record := a.path(resource.DataRecord(r.Project, r.Name))
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return err
	}
	return writeFile(record, "", 0o600)
}

// checkData looks at what is where the VM's data disk goes. Something that
// is not a plain file is not spawnah's to write through, and a smaller disk
// than there is would cut off whatever the guest keeps at its end.
func (a *Applier) checkData(act plan.Action) error {
	r := *act.Desired
	if r.VM.Data == 0 {
		return nil
	}
	path := a.path(resource.DataPath(r.Project, r.Name))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// A disk spawnah made and has not removed is on record, apart from
		// the disk itself. With the record there and the disk not, the disk
		// has not gone by spawnah's doing: more likely what holds it is not
		// mounted, and an empty disk made in its place would be formatted
		// and used by the guest, with the real one in the way later.
		// A VM made before records were kept has none until its next start
		// writes one, so the unit's own spec counts as well.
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
	switch e.Kind {
	case resource.KindContainer:
		// A container owns nothing but its unit: its root and its binds
		// are the host's.
	case resource.KindVM:
		if err := os.RemoveAll(a.path(resource.VMDir(e.Project, e.Name))); err != nil {
			return err
		}
		if err := a.removeData(e.Project, e.Name); err != nil {
			return err
		}
	default:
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
		// A VM that was stopped is not in trouble, whatever it was in.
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
// Empty when nothing is.
func (a *Applier) Missing(x host.Existing) string {
	switch x.Kind {
	case resource.KindVM:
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

// CleanProject removes a project's data directory. Call it once every
// resource of the project is gone: whatever is left then belongs to nothing,
// such as the directory of a VM whose creation failed part-way.
func (a *Applier) CleanProject(project string) error {
	// Data disks are kept outside the project's directory. A project's name
	// has no "-" in it, so the pattern matches no other project's.
	volumes, err := filepath.Glob(a.path(resource.DataPath(project, "*")))
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if err := os.Remove(v); err != nil {
			return err
		}
	}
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
