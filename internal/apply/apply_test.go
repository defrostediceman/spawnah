// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

const spec = `
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[vm.web]
image = "quay.io/example/os:1"
memory = "4G"
networks = ["lan"]

[vm.web.inject]
hostname = "web"
root_ssh_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeKeyForTests test@example"]
`

type fakeSystemd struct {
	calls  []string
	failOn string
	// onCall, if set, is called with each call as it is made.
	onCall func(string)
	// failIf, if set, fails the calls it says.
	failIf func(string) bool
}

// do makes no call once ctx is cancelled, and fails one it is cancelled
// during, as running systemctl does.
func (s *fakeSystemd) do(ctx context.Context, call string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls = append(s.calls, call)
	if s.onCall != nil {
		s.onCall(call)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.failOn != "" && strings.HasPrefix(call, s.failOn) || s.failIf != nil && s.failIf(call) {
		return errors.New("systemd said no")
	}
	return nil
}

func (s *fakeSystemd) DaemonReload(ctx context.Context) error      { return s.do(ctx, "reload") }
func (s *fakeSystemd) Enable(ctx context.Context, u string) error  { return s.do(ctx, "enable "+u) }
func (s *fakeSystemd) Disable(ctx context.Context, u string) error { return s.do(ctx, "disable "+u) }
func (s *fakeSystemd) Start(ctx context.Context, u string) error   { return s.do(ctx, "start "+u) }
func (s *fakeSystemd) Restart(ctx context.Context, u string) error { return s.do(ctx, "restart "+u) }
func (s *fakeSystemd) Stop(ctx context.Context, u string) error    { return s.do(ctx, "stop "+u) }

type fixture struct {
	t        *testing.T
	root     string
	unitDir  string
	sd       *fakeSystemd
	a        *Applier
	builds   int
	mustPull bool
	unpacks  int
	digest   string
	getent   bool
	downs    []string
	converts []string
}

func newFixture(t *testing.T) *fixture {
	root := t.TempDir()
	f := &fixture{t: t, root: root, unitDir: filepath.Join(root, "units"), sd: &fakeSystemd{}}
	if err := os.MkdirAll(f.unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "base.raw")
	if err := os.WriteFile(base, []byte("base disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.a = &Applier{
		Systemd: f.sd,
		Base: func(_ context.Context, _ *resource.VM, mustPull bool) (string, error) {
			f.builds++
			f.mustPull = mustPull
			return base, nil
		},
		Convert: func(_ context.Context, src, _, dst string) error {
			f.converts = append(f.converts, src)
			return os.WriteFile(dst, []byte("copied disk"), 0o644)
		},
		NetDown: func(bridge, _ string) error { f.downs = append(f.downs, bridge); return nil },
		IsBridge: func(name string) error {
			if name != "br0" {
				return errors.New("the host has no interface " + name)
			}
			return nil
		},
		Unit:    unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.unitDir},
		TreeDir: "/trees",
		Root:    root,
		Logf:    t.Logf,
	}
	f.digest = "sha256:1"
	f.a.Tree = func(_ context.Context, name string, mustPull bool) (image.Tree, string, error) {
		f.unpacks++
		f.mustPull = mustPull
		t := image.Tree{Name: "tree" + strings.TrimPrefix(f.digest, "sha256:"), Image: name, Digest: f.digest,
			Config: resource.ImageConfig{Cmd: []string{"/bin/app"}, WorkingDir: "/srv"}}
		dir := filepath.Join(root, "trees", t.Name)
		if err := os.MkdirAll(filepath.Join(dir, "rootfs", "usr", "bin"), 0o755); err != nil {
			return image.Tree{}, "", err
		}
		if f.getent {
			if err := os.WriteFile(filepath.Join(dir, "rootfs", "usr", "bin", "getent"), nil, 0o755); err != nil {
				return image.Tree{}, "", err
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "image.json"), []byte("{}"), 0o600); err != nil {
			return image.Tree{}, "", err
		}
		return t, filepath.Join(dir, "rootfs"), nil
	}
	return f
}

func (f *fixture) converge(toml string) []plan.Action {
	f.t.Helper()
	c, err := config.Parse(toml, f.t.TempDir())
	if err != nil {
		f.t.Fatal(err)
	}
	actions := plan.Diff(resource.FromConfig(c), f.existing())
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), actions); err != nil {
		f.t.Fatal(err)
	}
	return actions
}

func (f *fixture) existing() []host.Existing {
	f.t.Helper()
	existing, err := host.Discover(f.unitDir, "lab")
	if err != nil {
		f.t.Fatal(err)
	}
	for i := range existing {
		existing[i].Active = true
	}
	return existing
}

func (f *fixture) vmFile(name string) string {
	return filepath.Join(f.root, resource.VMDir("lab", "web"), name)
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCreate(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)

	want := "reload, enable spawnah-lab-net-lan.service, restart spawnah-lab-net-lan.service, " +
		"reload, enable spawnah-lab-vm-web.service, restart spawnah-lab-vm-web.service"
	if got := strings.Join(f.sd.calls, ", "); got != want {
		t.Errorf("systemd calls:\n got %s\nwant %s", got, want)
	}
	if read(t, f.vmFile("disk.raw")) != "base disk" {
		t.Error("vm disk is not a clone of the base")
	}
	if got := read(t, f.vmFile("creds/system.hostname")); got != "web" {
		t.Errorf("hostname credential = %q", got)
	}
	if !strings.HasPrefix(read(t, f.vmFile("creds/ssh.authorized_keys.root")), "ssh-ed25519 ") {
		t.Error("ssh key credential is wrong")
	}
	if info, _ := os.Stat(f.vmFile("creds/ssh.authorized_keys.root")); info.Mode().Perm() != 0o600 {
		t.Errorf("credential mode = %v", info.Mode().Perm())
	}
	if _, err := os.Stat(f.vmFile("creds/" + unit.CredConsole)); !errors.Is(err, os.ErrNotExist) {
		t.Error("console autologin was set up without being asked for")
	}
	if len(f.converge(spec)) != 0 {
		t.Error("applying twice is not a no-op")
	}

	f.converge(spec + "console_autologin = true\nreboot_on_panic = true\n")
	if got := read(t, f.vmFile("creds/"+unit.CredSysctl)); got != "kernel.panic = 10\n" {
		t.Errorf("panic sysctl = %q", got)
	}
	if !strings.Contains(read(t, f.vmFile("creds/"+unit.CredConsole)), "--autologin root") {
		t.Error("console autologin drop-in is missing")
	}
	f.converge(spec)
	if _, err := os.Stat(f.vmFile("creds/" + unit.CredConsole)); !errors.Is(err, os.ErrNotExist) {
		t.Error("console autologin stayed after it was turned off")
	}
}

func TestUpdateKeepsDisk(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}

	changed := strings.Replace(spec, `memory = "4G"`, `memory = "8G"`, 1)
	changed = strings.Replace(changed, `hostname = "web"`+"\n", "", 1)
	f.converge(changed)

	if got := strings.Join(f.sd.calls, ", "); got != "reload, enable spawnah-lab-vm-web.service, restart spawnah-lab-vm-web.service" {
		t.Errorf("systemd calls: %s", got)
	}
	if read(t, f.vmFile("disk.raw")) != "guest wrote this" {
		t.Error("update replaced the disk")
	}
	if f.builds != 1 {
		t.Errorf("update built a disk (%d builds)", f.builds)
	}
	if _, err := os.Stat(f.vmFile("creds/system.hostname")); !errors.Is(err, os.ErrNotExist) {
		t.Error("credential removed from the spec is still on disk")
	}
	if !strings.Contains(read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")), "--ram=8589934592") {
		t.Error("unit was not re-rendered")
	}
}

// A larger disk is the same one grown, before the unit says so: a run that
// fails on the way leaves the change to be planned again.
func TestLargerDiskIsGrown(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	disk, unitFile := f.vmFile("disk.raw"), filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")
	if err := os.WriteFile(disk, []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}
	larger := strings.Replace(spec, `memory = "4G"`, "memory = \"4G\"\ndisk = \"20G\"", 1)
	c, err := config.Parse(larger, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	was := read(t, unitFile)
	up := func() error {
		t.Helper()
		actions := plan.Diff(resource.FromConfig(c), f.existing())
		if len(actions) != 1 || actions[0].Op != plan.Update || actions[0].Destructive() {
			t.Fatalf("actions = %+v", actions)
		}
		f.sd.calls = nil
		return f.a.Apply(context.Background(), actions)
	}

	// The file cannot be grown: nothing is restarted or recorded.
	aside := disk + ".aside"
	if err := errors.Join(os.Rename(disk, aside), os.Mkdir(disk, 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := up(); err == nil || !strings.Contains(err.Error(), "growing the disk") || len(f.sd.calls) != 0 || read(t, unitFile) != was {
		t.Errorf("err = %v, systemd calls = %q", err, f.sd.calls)
	}
	if err := errors.Join(os.Remove(disk), os.Rename(aside, disk)); err != nil {
		t.Fatal(err)
	}
	// Grown, and the VM not started on it: the old unit is put back.
	f.sd.failOn = "restart spawnah-lab-vm-web"
	if err := up(); err == nil || read(t, unitFile) != was {
		t.Errorf("a restart that failed: err = %v", err)
	}
	f.sd.failOn = ""
	if err := up(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(disk)
	if err != nil || info.Size() != 20<<30 {
		t.Fatalf("disk: %v, %v", info, err)
	}
	file, err := os.Open(disk)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	start := make([]byte, 16)
	if _, err := file.Read(start); err != nil || string(start) != "guest wrote this" || f.builds != 1 {
		t.Errorf("disk starts %q, %v; %d builds", start, err, f.builds)
	}
	if !strings.Contains(read(t, unitFile), "\nBase=base\n") {
		t.Error("the cached disk it came from is no longer on record")
	}
	if left := plan.Diff(resource.FromConfig(c), f.existing()); len(left) != 0 {
		t.Errorf("left to do: %+v", left)
	}
}

// A copy of a disk file larger than the spec's disk is not cut down to it.
func TestLargerCopyIsLeftAsItIs(t *testing.T) {
	f := newFixture(t)
	src := filepath.Join(t.TempDir(), "src.raw")
	if err := os.WriteFile(src, []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	from := "project = \"lab\"\n[vm.web]\ndisk_from = \"" + src + "\"\n"
	f.converge(from)
	if err := os.Truncate(f.vmFile("disk.raw"), 30<<30); err != nil {
		t.Fatal(err)
	}
	if actions := f.converge(from + "disk = \"20G\"\n"); len(actions) != 1 || actions[0].Op != plan.Update {
		t.Fatalf("actions = %+v", actions)
	}
	if info, err := os.Stat(f.vmFile("disk.raw")); err != nil || info.Size() != 30<<30 || len(f.converts) != 1 {
		t.Errorf("disk: %v, %v; copies: %q", info, err, f.converts)
	}
}

func TestReplaceRebuildsDisk(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	for name, content := range map[string]string{"disk.raw": "guest wrote this", "tpm/state": "sealed"} {
		if err := os.MkdirAll(filepath.Dir(f.vmFile(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.vmFile(name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	f.converge(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1))

	if f.sd.calls[0] != "stop spawnah-lab-vm-web.service" {
		t.Errorf("replace did not stop the vm first: %v", f.sd.calls)
	}
	if read(t, f.vmFile("disk.raw")) != "base disk" {
		t.Error("replace kept the old disk")
	}
	if _, err := os.Stat(f.vmFile("tpm/state")); !errors.Is(err, os.ErrNotExist) {
		t.Error("replace kept the old TPM state")
	}
	for _, d := range []string{replacedDir("lab", "web"), replacedDir("lab", "web") + ".gone"} {
		if _, err := os.Stat(filepath.Join(f.root, d)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the old disk was left: %s: %v", d, err)
		}
	}
}

// A replace that fails once the VM is stopped puts its old disk, TPM state
// and firmware variables back: nothing is lost until the new VM is in place.
func TestFailedReplaceKeepsTheOldDisk(t *testing.T) {
	for _, how := range []string{"copy", "restart spawnah-lab-vm-web"} {
		f := newFixture(t)
		f.converge(spec)
		for name, content := range map[string]string{"disk.raw": "guest wrote this", "tpm/state": "sealed"} {
			if err := os.MkdirAll(filepath.Dir(f.vmFile(name)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.vmFile(name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if how == "copy" {
			f.failCopy()
		} else {
			f.sd.failOn = how
		}
		c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
		err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
		if err == nil || !strings.Contains(err.Error(), "were put back") {
			t.Fatalf("%s: err = %v", how, err)
		}
		if read(t, f.vmFile("disk.raw")) != "guest wrote this" || read(t, f.vmFile("tpm/state")) != "sealed" {
			t.Errorf("%s: the old disk or TPM state was lost", how)
		}
		if _, err := os.Stat(filepath.Join(f.root, replacedDir("lab", "web"))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: left put by: %v", how, err)
		}
		// It was running, and runs again on its old disk, started and not
		// enabled: whether it starts at boot is as it was.
		calls := f.sd.calls
		if last := calls[len(calls)-1]; last != "start spawnah-lab-vm-web.service" {
			t.Errorf("%s: not started again: %q", how, calls)
		}
		if n := len(calls); n > 1 && calls[n-2] == "enable spawnah-lab-vm-web.service" {
			t.Errorf("%s: enabled to start again: %q", how, calls)
		}
	}
}

// A VM that was not running is not started by having its old disk put back.
func TestPutBackLeavesAStoppedVMStopped(t *testing.T) {
	f := newFixture(t)
	manual := strings.Replace(spec, `memory = "4G"`, `memory = "4G"`+"\nautostart = false", 1)
	f.converge(manual)
	kept := filepath.Join(f.root, replacedDir("lab", "web"))
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "disk.raw"), []byte("OLD"), 0o600); err != nil {
		t.Fatal(err)
	}
	existing := f.existing()
	for i := range existing {
		existing[i].Active = false
	}
	c, _ := config.Parse(strings.Replace(manual, `memory = "4G"`, `memory = "4G"`+"\ncpus = 3", 1), t.TempDir())
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing)); err != nil {
		t.Fatal(err)
	}
	if got := read(t, f.vmFile("disk.raw")); got != "OLD" {
		t.Errorf("not put back: disk = %q", got)
	}
	for _, call := range f.sd.calls {
		if strings.HasPrefix(call, "start spawnah-lab-vm-web") || strings.HasPrefix(call, "restart spawnah-lab-vm-web") {
			t.Errorf("started: %q", f.sd.calls)
		}
	}
}

// A start from outside spawnah while a replace runs finds what it put by
// locked and leaves it; past the point of no return there is nothing for it.
func TestReplaceHoldsWhatItPutsBy(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	base, calls := f.a.Base, 0
	var during, after error
	var duringBack, afterBack bool
	f.a.Base = func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error) {
		// The second time is the copy, once the VM's directory is put by.
		if calls++; calls == 2 {
			duringBack, during = RestoreReplaced(f.root, "lab", "web")
		}
		return base(ctx, vm, mustPull)
	}
	f.sd.onCall = func(call string) {
		if strings.HasPrefix(call, "restart spawnah-lab-vm-web") {
			afterBack, after = RestoreReplaced(f.root, "lab", "web")
		}
	}
	f.converge(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1))
	if duringBack || !errors.Is(during, ErrReplacing) {
		t.Errorf("during the replace: %v, %v", duringBack, during)
	}
	if afterBack || after != nil {
		t.Errorf("at the new unit's start: %v, %v", afterBack, after)
	}
	if read(t, f.vmFile("disk.raw")) != "base disk" {
		t.Error("not replaced")
	}
}

// A replace whose new unit is not taken up, with no old unit to put back,
// keeps the old disk and says where: never put under a unit not its own.
func TestFailedReplaceWithNoOldUnitKeepsTheDiskAside(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}
	existing := f.existing()
	if err := os.Remove(filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")); err != nil {
		t.Fatal(err)
	}
	f.sd.failOn = "restart spawnah-lab-vm-web"
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing))
	gone := filepath.Join(f.root, replacedDir("lab", "web")) + ".gone"
	if err == nil || !strings.Contains(err.Error(), "kept in "+gone) {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, filepath.Join(gone, "disk.raw")); got != "guest wrote this" {
		t.Errorf("kept = %q", got)
	}
}

// A replace whose new unit systemd took up and kept, its old unit written
// back but not reloaded, keeps the old disk aside: systemd would run the
// new unit on it.
func TestFailedReplaceSystemdKeptKeepsTheDiskAside(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted := false
	f.sd.failIf = func(call string) bool {
		if strings.HasPrefix(call, "restart spawnah-lab-vm-web") {
			restarted = true
			return true
		}
		return call == "reload" && restarted
	}
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	gone := filepath.Join(f.root, replacedDir("lab", "web")) + ".gone"
	if err == nil || !strings.Contains(err.Error(), "kept in "+gone) {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, filepath.Join(gone, "disk.raw")); got != "guest wrote this" {
		t.Errorf("kept = %q", got)
	}
}

// A running VM whose cut-short replace is put back runs again, even when the
// replace that follows cannot have its image.
func TestPutBackBeforeAFailedReplaceStartsTheVM(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	kept := filepath.Join(f.root, replacedDir("lab", "web"))
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "disk.raw"), []byte("OLD"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.a.Base = func(context.Context, *resource.VM, bool) (string, error) { return "", errors.New("no such image") }
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil {
		t.Fatal("no error")
	}
	if got := read(t, f.vmFile("disk.raw")); got != "OLD" {
		t.Errorf("disk = %q", got)
	}
	if last := f.sd.calls[len(f.sd.calls)-1]; last != "start spawnah-lab-vm-web.service" {
		t.Errorf("not started again: %q", f.sd.calls)
	}
}

// spawnah puts back what a cut-short replace put by only once vm-run, which
// holds it while it puts it back itself, is done: the two never at once.
func TestPutBackWaitsForVMRun(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	kept := filepath.Join(f.root, replacedDir("lab", "web"))
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(kept)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `memory = "4G"`+"\ncpus = 3", 1), t.TempDir())
	actions := plan.Diff(resource.FromConfig(c), f.existing())
	done := make(chan error, 1)
	go func() { done <- f.a.Apply(context.Background(), actions) }()
	select {
	case err := <-done:
		t.Fatalf("did not wait for the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	// As vm-run would: put back, then let go.
	if err := os.RemoveAll(filepath.Dir(f.vmFile("disk.raw"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(kept, filepath.Dir(f.vmFile("disk.raw"))); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The unit puts back what a replace cut short put by before each start.
func TestRestoreReplaced(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, resource.VMDir("lab", "web"))
	kept := filepath.Join(root, replacedDir("lab", "web"))
	if back, err := RestoreReplaced(root, "lab", "web"); back || err != nil {
		t.Errorf("nothing put by: %v, %v", back, err)
	}
	for d, content := range map[string]string{dir: "half", kept: "OLD"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "disk.raw"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if back, err := RestoreReplaced(root, "lab", "web"); !back || err != nil {
		t.Fatalf("put back: %v, %v", back, err)
	}
	if got := read(t, filepath.Join(dir, "disk.raw")); got != "OLD" {
		t.Errorf("disk = %q", got)
	}
	if _, err := os.Stat(kept); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("left put by: %v", err)
	}

	// While a replace holds what it put by, it is not put back from under it.
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(kept)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if back, err := RestoreReplaced(root, "lab", "web"); back || !errors.Is(err, ErrReplacing) {
		t.Errorf("during a replace: %v, %v", back, err)
	}
	if got := read(t, filepath.Join(dir, "disk.raw")); got != "OLD" {
		t.Errorf("disk during a replace = %q", got)
	}
}

// A replace cut short by a crash, once the VM's directory was put by, loses
// nothing at the next run: neither a replace again that fails, nor a start.
func TestCutShortReplaceIsPutBack(t *testing.T) {
	for _, next := range []string{"replace", "start"} {
		f := newFixture(t)
		f.converge(spec)
		if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Where the crash left it: put by, and a half-made disk in its place.
		kept := filepath.Join(f.root, replacedDir("lab", "web"))
		if err := os.Rename(filepath.Dir(f.vmFile("disk.raw")), kept); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(f.vmFile("disk.raw")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.vmFile("disk.raw"), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		existing := f.existing()
		for i := range existing {
			existing[i].Active = false
		}
		text := spec
		if next == "replace" {
			text = strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1)
			f.a.Base = func(context.Context, *resource.VM, bool) (string, error) { return "", errors.New("no such image") }
		}
		c, _ := config.Parse(text, t.TempDir())
		_ = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing))
		if got := read(t, f.vmFile("disk.raw")); got != "guest wrote this" {
			t.Errorf("%s: disk = %q", next, got)
		}
		if _, err := os.Stat(kept); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: left put by: %v", next, err)
		}
	}
}

// What a replace put by is put back only if the replace never reached its
// new unit: past that point, as after a --replace that wrote a unit like the
// old one, the old disk is only space and never put back over what the
// guest has written since. A VM that was running when it is put back is
// stopped first and runs again after.
func TestReplacedIsPutBackOnlyBeforeTheNewUnit(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	kept := filepath.Join(f.root, replacedDir("lab", "web"))
	plant := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "disk.raw"), []byte("OLD"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("new guest data"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Left past the point of no return, the unit the same as before.
	plant(kept + ".gone")
	cpus := strings.Replace(spec, `memory = "4G"`, `memory = "4G"`+"\ncpus = 3", 1)
	f.converge(cpus)
	if got := read(t, f.vmFile("disk.raw")); got != "new guest data" {
		t.Errorf("put back over the new VM: disk = %q", got)
	}
	if _, err := os.Stat(kept + ".gone"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("left: %v", err)
	}

	// Cut short before the new unit, while running: stopped, put back,
	// started again.
	plant(kept)
	existing := f.existing()
	for i := range existing {
		existing[i].Disabled = true
	}
	c, _ := config.Parse(cpus, t.TempDir())
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing)); err != nil {
		t.Fatal(err)
	}
	if got := read(t, f.vmFile("disk.raw")); got != "OLD" {
		t.Errorf("not put back: disk = %q", got)
	}
	calls := strings.Join(f.sd.calls, "\n")
	stop, start := strings.Index(calls, "stop spawnah-lab-vm-web"), strings.Index(calls, "start spawnah-lab-vm-web")
	if stop < 0 || start < stop {
		t.Errorf("not stopped before and started after: %q", f.sd.calls)
	}
}

// A replace given up at its new unit, past the point of no return, still
// puts the old disk back.
func TestReplaceFailedAtTheUnitPutsBack(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.sd.failOn = "reload"
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "were put back") {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, f.vmFile("disk.raw")); got != "guest wrote this" {
		t.Errorf("disk = %q", got)
	}
	for _, d := range []string{replacedDir("lab", "web"), replacedDir("lab", "web") + ".gone"} {
		if _, err := os.Stat(filepath.Join(f.root, d)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("left: %s: %v", d, err)
		}
	}
}

// guestWrote gives the VM a disk and TPM state that no image has.
func (f *fixture) guestWrote() {
	f.t.Helper()
	for name, content := range map[string]string{"disk.raw": "guest wrote this", "tpm/state": "sealed"} {
		if err := os.MkdirAll(filepath.Dir(f.vmFile(name)), 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(f.vmFile(name), []byte(content), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

// guestKept checks that what guestWrote wrote is the VM's, and nothing is
// left put by.
func (f *fixture) guestKept() {
	f.t.Helper()
	if disk, tpm := read(f.t, f.vmFile("disk.raw")), read(f.t, f.vmFile("tpm/state")); disk != "guest wrote this" || tpm != "sealed" {
		f.t.Errorf("the old disk or TPM state was lost: disk = %q, TPM state = %q", disk, tpm)
	}
	f.nothingPutBy()
}

func (f *fixture) nothingPutBy() {
	f.t.Helper()
	for _, d := range []string{replacedDir("lab", "web"), replacedDir("lab", "web") + ".gone"} {
		if _, err := os.Stat(filepath.Join(f.root, d)); !errors.Is(err, os.ErrNotExist) {
			f.t.Errorf("left: %s: %v", d, err)
		}
	}
}

// failCopy has the copy of a replace fail, once the old disk is put by.
func (f *fixture) failCopy() {
	base, calls := f.a.Base, 0
	f.a.Base = func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error) {
		// The first time is before the VM is stopped.
		if calls++; calls == 2 {
			return "", errors.New("no space left on device")
		}
		return base(ctx, vm, mustPull)
	}
}

// A replace whose disk_from or uki has gone since the spec was read is
// refused with the VM still running, as one whose image cannot be had is.
func TestReplaceWithItsFileGoneLeavesTheVMAlone(t *testing.T) {
	for _, key := range []string{"disk_from", "uki"} {
		t.Run(key, func(t *testing.T) {
			f := newFixture(t)
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, []byte("MZ"), 0o600); err != nil {
				t.Fatal(err)
			}
			text := strings.Replace(spec, `image = "quay.io/example/os:1"`, key+` = "`+file+`"`, 1)
			f.converge(text)
			f.guestWrote()
			c, err := config.Parse(text, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			f.sd.calls = nil
			err = f.a.Apply(context.Background(), plan.DiffReplacing(resource.FromConfig(c), f.existing(), []string{"web"}))
			if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), file) {
				t.Fatalf("err = %v", err)
			}
			if len(f.sd.calls) != 0 {
				t.Fatalf("the VM was touched: %q", f.sd.calls)
			}
			f.guestKept()
		})
	}
}

// A replace that is cancelled, as by Ctrl-C, still puts the old disk back
// and has the VM running again: neither is done with what was cancelled.
func TestCancelledReplacePutsBack(t *testing.T) {
	for _, during := range []string{"copy", "restart"} {
		t.Run(during, func(t *testing.T) {
			f := newFixture(t)
			f.converge(spec)
			f.guestWrote()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if during == "copy" {
				// The second time is the copy, once the VM is stopped.
				base, calls := f.a.Base, 0
				f.a.Base = func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error) {
					if calls++; calls == 2 {
						cancel()
						return "", ctx.Err()
					}
					return base(ctx, vm, mustPull)
				}
			} else {
				f.sd.onCall = func(call string) {
					if call == "restart spawnah-lab-vm-web.service" {
						cancel()
					}
				}
			}
			c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
			f.sd.calls = nil
			err := f.a.Apply(ctx, plan.Diff(resource.FromConfig(c), f.existing()))
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "were put back") {
				t.Errorf("err = %v", err)
			}
			f.guestKept()
			if !slices.Contains(f.sd.calls, "start spawnah-lab-vm-web.service") {
				t.Errorf("not started again: %q", f.sd.calls)
			}
		})
	}
}

// A VM that was stopped has its old disk back after a replace that fails, and
// stays stopped.
func TestFailedReplaceLeavesAStoppedVMStopped(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	existing := f.existing()
	for i := range existing {
		existing[i].Active = existing[i].Kind != resource.KindVM
	}
	f.failCopy()
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	f.sd.calls = nil
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing))
	if err == nil || !strings.Contains(err.Error(), "were put back") {
		t.Errorf("err = %v", err)
	}
	f.guestKept()
	for _, call := range f.sd.calls {
		if call == "start spawnah-lab-vm-web.service" || call == "restart spawnah-lab-vm-web.service" {
			t.Errorf("started: %q", f.sd.calls)
		}
	}
}

// An older disk that could not be removed when the replace began is only
// space, and does not stop this one's from being put by in its place.
func TestLeftoverDiskIsNotInAReplacesWay(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	gone := filepath.Join(f.root, replacedDir("lab", "web")) + ".gone"
	f.sd.onCall = func(call string) {
		// By now the replace has tried to remove what an earlier one left.
		if call != "stop spawnah-lab-vm-web.service" {
			return
		}
		if err := os.MkdirAll(gone, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gone, "disk.raw"), []byte("OLDER"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.converge(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1))
	if got := read(t, f.vmFile("disk.raw")); got != "base disk" {
		t.Errorf("not replaced: disk = %q", got)
	}
	f.nothingPutBy()
}

// A replace that fails at its new unit and cannot write the old one back
// keeps the old disk aside and says where: the unit there is not its own.
func TestFailedReplaceThatCannotWriteTheOldUnitKeepsTheDiskAside(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	f.sd.failOn = "restart spawnah-lab-vm-web"
	f.sd.onCall = func(call string) {
		if strings.HasPrefix(call, f.sd.failOn) {
			// In the way of the file the unit is written to first.
			if err := os.Mkdir(filepath.Join(f.unitDir, "spawnah-lab-vm-web.service.tmp"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	f.sd.calls = nil
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	gone := filepath.Join(f.root, replacedDir("lab", "web")) + ".gone"
	if err == nil || !strings.Contains(err.Error(), "putting back the unit it replaces") || !strings.Contains(err.Error(), "kept in "+gone) {
		t.Fatalf("err = %v", err)
	}
	if disk, tpm := read(t, filepath.Join(gone, "disk.raw")), read(t, filepath.Join(gone, "tpm/state")); disk != "guest wrote this" || tpm != "sealed" {
		t.Errorf("kept: disk = %q, TPM state = %q", disk, tpm)
	}
	if got := read(t, f.vmFile("disk.raw")); got != "base disk" {
		t.Errorf("the new unit's disk = %q", got)
	}
	if slices.Contains(f.sd.calls, "start spawnah-lab-vm-web.service") {
		t.Errorf("started again on a unit that failed: %q", f.sd.calls)
	}
}

// A replace that cannot stop the VM leaves it alone: its disk is not moved
// from under it.
func TestReplaceOfAVMThatDoesNotStopLeavesItAlone(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	f.sd.failOn = "stop spawnah-lab-vm-web"
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil {
		t.Error("no error")
	}
	f.guestKept()
	if got := strings.Join(f.sd.calls, ", "); got != "stop spawnah-lab-vm-web.service" {
		t.Errorf("systemd calls = %s", got)
	}
}

// A replace that fails holds the old disk until it is put back: a start from
// outside spawnah does not put it back at the same time.
func TestFailedReplaceHoldsTheOldDiskUntilItIsPutBack(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	f.failCopy()
	tried := false
	f.sd.onCall = func(call string) {
		// The second stop is the undo's, with the old disk still put by.
		if _, err := os.Stat(filepath.Join(f.root, replacedDir("lab", "web"))); err != nil || !strings.HasPrefix(call, "stop ") {
			return
		}
		tried = true
		if back, err := RestoreReplaced(f.root, "lab", "web"); back || !errors.Is(err, ErrReplacing) {
			t.Errorf("while it is put back: %v, %v", back, err)
		}
	}
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "were put back") || !tried {
		t.Errorf("err = %v, tried = %v", err, tried)
	}
	f.guestKept()
}

// When the undo of a failed replace fails too, both errors are said. The old
// disk is not put under a VM that does not stop, and where it is kept is said.
func TestFailedUndoOfAReplaceIsSaid(t *testing.T) {
	for _, fails := range []string{"stop", "start"} {
		t.Run(fails, func(t *testing.T) {
			f := newFixture(t)
			f.converge(spec)
			f.guestWrote()
			f.failCopy()
			kept := filepath.Join(f.root, replacedDir("lab", "web"))
			f.sd.failIf = func(call string) bool {
				// Not the stop before the old disk is put by.
				_, err := os.Stat(kept)
				return call == fails+" spawnah-lab-vm-web.service" && (fails == "start" || err == nil)
			}
			c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
			f.sd.calls = nil
			err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
			if err == nil || !strings.Contains(err.Error(), "no space left on device") || !strings.Contains(err.Error(), "systemd said no") {
				t.Fatalf("err = %v", err)
			}
			if fails == "start" {
				f.guestKept()
				return
			}
			if !strings.Contains(err.Error(), "kept in "+kept) {
				t.Errorf("err = %v", err)
			}
			if disk, tpm := read(t, filepath.Join(kept, "disk.raw")), read(t, filepath.Join(kept, "tpm/state")); disk != "guest wrote this" || tpm != "sealed" {
				t.Errorf("kept: disk = %q, TPM state = %q", disk, tpm)
			}
			if slices.Contains(f.sd.calls, "start spawnah-lab-vm-web.service") {
				t.Errorf("started without its disk: %q", f.sd.calls)
			}
		})
	}
}

// A replace whose new unit cannot be written puts the old disk back: the unit
// there is still the old disk's.
func TestReplaceThatCannotWriteItsUnitPutsBack(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	// In the way of the file the unit is written to first.
	if err := os.Mkdir(filepath.Join(f.unitDir, "spawnah-lab-vm-web.service.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "were put back") {
		t.Errorf("err = %v", err)
	}
	f.guestKept()
}

// Where the old disk is kept is said when it cannot be made the VM's again.
func TestOldDiskThatCannotBePutBackIsSaid(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	f.guestWrote()
	kept := filepath.Join(f.root, replacedDir("lab", "web"))
	f.sd.failOn = "restart spawnah-lab-vm-web"
	f.sd.onCall = func(call string) {
		if strings.HasPrefix(call, f.sd.failOn) {
			// No directory is renamed over a link, and one to nowhere reads
			// as nothing there.
			if err := os.Symlink("nowhere", kept); err != nil {
				t.Fatal(err)
			}
		}
	}
	c, _ := config.Parse(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1), t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "systemd said no") || !strings.Contains(err.Error(), "kept in "+kept+".gone") {
		t.Errorf("err = %v", err)
	}
	if got := read(t, filepath.Join(kept+".gone", "disk.raw")); got != "guest wrote this" {
		t.Errorf("kept: disk = %q", got)
	}
}

// What a replace cut short put by goes when the VM is made or deleted.
func TestLeftoverReplacedDirIsRemoved(t *testing.T) {
	f := newFixture(t)
	kept := filepath.Join(f.root, replacedDir("lab", "web"))
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	f.converge(spec)
	if _, err := os.Stat(kept); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("left after a create: %v", err)
	}
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	f.converge("project = \"lab\"\n")
	if _, err := os.Stat(kept); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("left after a delete: %v", err)
	}
}

func TestDeleteAndClean(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	leases := filepath.Join(f.root, resource.LeaseFile("lab", "lan"))
	if err := os.MkdirAll(filepath.Dir(leases), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leases, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}

	f.converge("project = \"lab\"\n")

	want := "stop spawnah-lab-vm-web.service, disable spawnah-lab-vm-web.service, reload, " +
		"stop spawnah-lab-net-lan.service, disable spawnah-lab-net-lan.service, reload"
	if got := strings.Join(f.sd.calls, ", "); got != want {
		t.Errorf("systemd calls:\n got %s\nwant %s", got, want)
	}
	if len(f.downs) != 1 || f.downs[0] != resource.BridgeName("lab", "lan") {
		t.Errorf("net down calls = %v", f.downs)
	}
	if left := f.existing(); len(left) != 0 {
		t.Errorf("units left: %v", left)
	}
	// Something a failed create left behind must not block the clean-up.
	if err := os.MkdirAll(filepath.Join(f.root, resource.VMDir("lab", "half"), "creds"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.a.CleanProject("lab", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.root, resource.ProjectDir("lab"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("project directory left behind: %v", err)
	}
}

// A network's unit that an older version wrote is written again, and nothing
// is started, stopped or restarted for it: not the network, nor what is on it.
func TestDatedUnitIsWrittenAgain(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	path := filepath.Join(f.unitDir, "spawnah-lab-net-lan.service")
	web := read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service"))
	now := read(t, path)
	old := strings.Replace(now, "RestartSec=1\n", "", 1)
	old, _, _ = strings.Cut(old, "Sum=")
	old += "Sum=" + host.Sum(old) + "\n"
	c, err := config.Parse(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	apply := func(change func(*host.Existing)) error {
		t.Helper()
		if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		existing := f.existing()
		if change != nil {
			change(&existing[0])
		}
		f.sd.calls = nil
		return f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing))
	}
	if err := apply(nil); err != nil || !slices.Equal(f.sd.calls, []string{"reload"}) {
		t.Errorf("%v, systemd calls: %q", err, f.sd.calls)
	}
	if read(t, path) != now || read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")) != web {
		t.Error("the units are not as this version writes them")
	}
	if left := plan.Diff(resource.FromConfig(c), f.existing()); len(left) != 0 {
		t.Errorf("a second plan has %d actions", len(left))
	}

	err = apply(func(e *host.Existing) { e.Active = false })
	if want := []string{"reload", "enable spawnah-lab-net-lan.service", "start spawnah-lab-net-lan.service"}; err != nil || !slices.Equal(f.sd.calls, want) || read(t, path) != now {
		t.Errorf("a stopped one: %v, systemd calls: %q", err, f.sd.calls)
	}

	// One systemd does not take up is as it was, for the next plan to find.
	f.sd.failOn = "reload"
	if err := apply(nil); err == nil || read(t, path) != old || !slices.Equal(f.sd.calls, []string{"reload"}) {
		t.Errorf("a failed reload: %v, systemd calls: %q", err, f.sd.calls)
	}
}

// So is a VM's for its data disk, before it is started if it is down. Its
// ports, which are as they were, are not looked at.
func TestDatedDataDiskUnitIsWrittenAgain(t *testing.T) {
	f := newFixture(t)
	spec := portGuest("web", "10.50.0.20", `"8443:443"`) + "data = \"64M\"\n"
	f.converge("project = \"lab\"\n" + portNet + spec)
	f.a.Published = func(context.Context, string, string, map[string][]string) error {
		t.Error("asked about ports")
		return nil
	}
	f.a.Listening = func() ([]Listener, error) { return []Listener{{Port: 8443}}, nil }
	path := filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")
	now := read(t, path)
	old, _, _ := strings.Cut(strings.NewReplacer(",create=open", "", "WantsMountsFor=\"/var/lib/storage/spawnah-lab-web.volume\"\n", "").Replace(now), "Sum=")
	old += "Sum=" + host.Sum(old) + "\n"
	for _, up := range []bool{true, false} {
		if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		existing, want := f.existing(), []string{"reload"}
		if !up {
			f.a.Published, f.a.Listening = nil, nil
			existing[1].Active = false
			want = append(want, "enable spawnah-lab-vm-web.service", "start spawnah-lab-vm-web.service")
		}
		f.sd.calls = nil
		err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(parsed(t, spec)), existing))
		if err != nil || !slices.Equal(f.sd.calls, want) || read(t, path) != now {
			t.Errorf("up %v: %v, systemd calls: %q\n%s", up, err, f.sd.calls, read(t, path))
		}
	}
}

func TestStartAndDown(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)

	f.sd.calls = nil
	if err := f.a.Down(context.Background(), f.existing()); err != nil {
		t.Fatal(err)
	}
	want := "stop spawnah-lab-vm-web.service, disable spawnah-lab-vm-web.service, " +
		"stop spawnah-lab-net-lan.service, disable spawnah-lab-net-lan.service"
	if got := strings.Join(f.sd.calls, ", "); got != want {
		t.Errorf("down:\n got %s\nwant %s", got, want)
	}
	if _, err := os.Stat(f.vmFile("disk.raw")); err != nil {
		t.Errorf("down removed the disk: %v", err)
	}

	c, _ := config.Parse(spec, t.TempDir())
	stopped := f.existing()
	for i := range stopped {
		stopped[i].Active = false
	}
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), stopped)); err != nil {
		t.Fatal(err)
	}
	want = "enable spawnah-lab-net-lan.service, start spawnah-lab-net-lan.service, " +
		"enable spawnah-lab-vm-web.service, start spawnah-lab-vm-web.service"
	if got := strings.Join(f.sd.calls, ", "); got != want {
		t.Errorf("up after down:\n got %s\nwant %s", got, want)
	}
}

func TestReplaceKeepsDiskWhenImageFails(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.a.Base = func(context.Context, *resource.VM, bool) (string, error) { return "", errors.New("no such image") }
	c, _ := config.Parse(strings.Replace(spec, "os:1", "os:typo", 1), t.TempDir())
	f.sd.calls = nil
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "no such image") {
		t.Fatalf("err = %v", err)
	}
	if len(f.sd.calls) != 0 {
		t.Errorf("the VM was touched before its new image was had: %v", f.sd.calls)
	}
	if read(t, f.vmFile("disk.raw")) != "guest wrote this" {
		t.Error("the old disk was lost to a replace that could not finish")
	}
}

func TestCreateDoesNotAdoptLeftoverDisk(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Dir(f.vmFile("disk.raw")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("some other image"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.converge(spec)
	if read(t, f.vmFile("disk.raw")) != "base disk" {
		t.Error("a new VM booted a disk left in its directory")
	}
}

func TestStartRebuildsMissingDisk(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.Remove(f.vmFile("disk.raw")); err != nil {
		t.Fatal(err)
	}
	existing := f.existing()
	for i := range existing {
		existing[i].Active = false
	}
	c, _ := config.Parse(spec, t.TempDir())
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), existing)); err != nil {
		t.Fatal(err)
	}
	if read(t, f.vmFile("disk.raw")) != "base disk" {
		t.Error("a VM was started without a disk")
	}
}

func TestFailedDeleteIsFoundAgain(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	c, _ := config.Parse("project = \"lab\"\n", t.TempDir())
	f.sd.failOn = "reload"
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil {
		t.Fatal("no error")
	}
	// Whatever was not finished must still be there to be planned again.
	f.sd.failOn = ""
	left := f.existing()
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), left)); err != nil {
		t.Fatal(err)
	}
	if got := f.existing(); len(got) != 0 {
		t.Errorf("left after the second run: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(f.root, resource.VMDir("lab", "web"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("vm directory orphaned: %v", err)
	}
}

func TestFailedImageLeavesNoVM(t *testing.T) {
	f := newFixture(t)
	f.a.Base = func(context.Context, *resource.VM, bool) (string, error) { return "", errors.New("no such image") }
	c, _ := config.Parse(spec, t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil))
	if err == nil || !strings.Contains(err.Error(), "vm.web: no such image") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, resource.VMDir("lab", "web"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("vm directory exists after a failed create: %v", err)
	}
	if got := f.existing(); len(got) != 1 || got[0].Kind != resource.KindNetwork {
		t.Errorf("units after a failed vm create: %+v", got)
	}
}

func TestApplyStopsAtFirstFailure(t *testing.T) {
	f := newFixture(t)
	f.sd.failOn = "restart spawnah-lab-net-lan"
	c, _ := config.Parse(spec, t.TempDir())
	err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil))
	if err == nil || !strings.Contains(err.Error(), "network.lan: systemd said no") {
		t.Fatalf("err = %v", err)
	}
	if f.builds != 0 {
		t.Error("carried on to the vm after its network failed")
	}
}

func TestMissingCredentialFileStopsBeforeAnyChange(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	token := filepath.Join(t.TempDir(), "token")
	withCred := spec + "[vm.web.inject.credentials]\n\"runner.token\" = \"" + token + "\"\n"

	c, err := config.Parse(withCred, t.TempDir())
	if err != nil {
		t.Fatalf("a credential file that is not there must not fail the spec: %v", err)
	}
	actions := plan.Diff(resource.FromConfig(c), f.existing())
	f.sd.calls = nil
	err = f.a.Apply(context.Background(), actions)
	if err == nil || !strings.Contains(err.Error(), "runner.token") || len(f.sd.calls) != 0 {
		t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
	}

	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.converge(withCred)
	if !strings.Contains(read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")), "--load-credential=runner.token:"+token) {
		t.Error("the unit does not load the credential")
	}
}

func TestDataDisk(t *testing.T) {
	f := newFixture(t)
	data := filepath.Join(f.root, resource.DataPath("lab", "web"))
	withData := func(size, disk string) string {
		return strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\ndisk = \""+disk+"\"\ndata = \""+size+"\"", 1)
	}
	size := func() int64 {
		info, err := os.Stat(data)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}

	f.converge(withData("64M", "10G"))
	if size() != 64<<20 {
		t.Fatalf("data disk is %d bytes", size())
	}
	if err := os.WriteFile(data, []byte("guest data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(data, 64<<20); err != nil {
		t.Fatal(err)
	}

	// A rebuilt VM keeps it, and a larger size grows it without touching
	// what is there.
	if actions := f.converge(withData("128M", "8G")); len(actions) != 1 || actions[0].Op != plan.Replace {
		t.Fatalf("actions = %v", actions)
	}
	if got := read(t, data)[:10]; got != "guest data" || size() != 128<<20 {
		t.Errorf("after replace: %q, %d bytes", got, size())
	}

	// A smaller size is refused before anything is stopped.
	c, err := config.Parse(withData("64M", "8G"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.sd.calls = nil
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "never shrunk") || len(f.sd.calls) != 0 {
		t.Errorf("err = %v, systemd calls = %q", err, f.sd.calls)
	}

	// Out of the spec it is detached and kept; it goes with the VM.
	f.converge(spec)
	if size() != 128<<20 {
		t.Error("the data disk went when the spec stopped asking for it")
	}
	f.converge("project = \"lab\"\n")
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the data disk outlived its VM: %v", err)
	}
}

func TestLeftoverDataDisk(t *testing.T) {
	f := newFixture(t)
	data := filepath.Join(f.root, resource.DataPath("lab", "web"))
	withData := strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\ndata = \"64M\"", 1)
	if err := os.MkdirAll(filepath.Dir(data), 0o700); err != nil {
		t.Fatal(err)
	}

	// Something that is not a plain file is refused before any action runs,
	// the network's included.
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(withData, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "not a plain file") || len(f.sd.calls) != 0 {
		t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
	}
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}

	// A disk with no unit, as after a unit file is lost, is taken up again
	// with what is on it.
	if err := os.WriteFile(data, []byte("guest data"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.converge(withData)
	if got := read(t, data); !strings.HasPrefix(got, "guest data") || len(got) != 64<<20 {
		t.Errorf("leftover disk: %q..., %d bytes", got[:10], len(got))
	}

	// Removing the project takes every disk of it, whatever owns them.
	stray := filepath.Join(f.root, resource.DataPath("lab", "gone"))
	other := filepath.Join(f.root, resource.DataPath("lab2", "web"))
	for _, p := range []string{stray, other} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	volumes, err := f.a.DataVolumes("lab")
	if err != nil || !slices.Equal(volumes, []string{resource.DataPath("lab", "gone"), resource.DataPath("lab", "web")}) {
		t.Fatalf("the project's data disks: %q, %v", volumes, err)
	}
	if err := f.a.CleanProject("lab", volumes); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stray data disk of the project is left: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another project's data disk was removed: %v", err)
	}
}

func TestMissingCredentialCommandStopsBeforeAnyChange(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	prog := filepath.Join(t.TempDir(), "mint")
	withCmd := spec + "[vm.web.inject.credential_commands]\n\"runner.token\" = [\"" + prog + "\"]\n"
	c, err := config.Parse(withCmd, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Not there, then there and not a program.
	for _, make := range []func(){func() {}, func() { _ = os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o600) }} {
		make()
		f.sd.calls = nil
		err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
		if err == nil || !strings.Contains(err.Error(), "not a program that can be run") || len(f.sd.calls) != 0 {
			t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
		}
	}
	if err := os.Chmod(prog, 0o700); err != nil {
		t.Fatal(err)
	}
	f.converge(withCmd)
}

func TestHostBridgeMustExist(t *testing.T) {
	f := newFixture(t)
	onBridge := func(name string) []plan.Action {
		c, err := config.Parse("project = \"lab\"\n[vm.web]\nimage = \"quay.io/example/os:1\"\nbridge = \""+name+"\"\n", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return plan.Diff(resource.FromConfig(c), f.existing())
	}
	err := f.a.Apply(context.Background(), onBridge("br9"))
	if err == nil || !strings.Contains(err.Error(), "no interface br9") || len(f.sd.calls) != 0 {
		t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
	}
	if err := f.a.Apply(context.Background(), onBridge("br0")); err != nil {
		t.Fatal(err)
	}
}

// A replace the registry's answer asked for must not be satisfied by the
// copy of the image the host already has: that is the image being replaced.
func TestReplaceForMovedImageMustPull(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if f.mustPull {
		t.Error("a create with nothing looked up insisted on the registry")
	}
	c, err := config.Parse(strings.Replace(spec, `memory = "4G"`, "memory = \"4G\"\nupgrade = \"rebuild\"", 1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired := resource.FromConfig(c)
	existing := f.existing()
	for i := range desired {
		if desired[i].Kind == resource.KindVM {
			desired[i].ImageDigest = "sha256:new"
		}
	}
	for i := range existing {
		if existing[i].Kind == resource.KindVM {
			existing[i].ImageDigest = "sha256:old"
		}
	}
	actions := plan.Diff(desired, existing)
	if len(actions) != 1 || actions[0].Op != plan.Replace {
		t.Fatalf("actions = %v", actions)
	}
	// Both before the VM is stopped, when a registry that does not answer
	// costs nothing yet, and for the copy.
	var pulls []bool
	base := f.a.Base
	f.a.Base = func(ctx context.Context, vm *resource.VM, mustPull bool) (string, error) {
		pulls = append(pulls, mustPull)
		return base(ctx, vm, mustPull)
	}
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if len(pulls) == 0 || slices.Contains(pulls, false) {
		t.Errorf("the replace would have settled for the host's copy of the image: must pull = %v", pulls)
	}
}

// The unit says which cached disk the VM's own was copied from, and goes on
// saying it while that disk is kept.
func TestUnitRecordsBaseDisk(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	unit := filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")
	want := func(when, base string) {
		t.Helper()
		if !strings.Contains(read(t, unit), "\nBase="+base+"\n") {
			t.Errorf("%s: want Base=%s in:\n%s", when, base, read(t, unit))
		}
	}
	want("create", "base")
	f.converge(strings.Replace(spec, "memory = \"4G\"", "memory = \"2G\"", 1))
	want("update", "base")

	other := filepath.Join(f.root, "other.raw")
	if err := os.WriteFile(other, []byte("other disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.a.Base = func(context.Context, *resource.VM, bool) (string, error) { return other, nil }

	// A start that has to make the disk again records the one it used.
	if err := os.RemoveAll(filepath.Dir(f.vmFile("disk.raw"))); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(strings.Replace(spec, "memory = \"4G\"", "memory = \"2G\"", 1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	existing := f.existing()
	for i := range existing {
		existing[i].Active = existing[i].Kind != resource.KindVM
	}
	actions := plan.Diff(resource.FromConfig(c), existing)
	if len(actions) != 1 || actions[0].Op != plan.Start {
		t.Fatalf("actions = %v", actions)
	}
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	want("start that rebuilt the disk", "other")
}

// A VM left to upgrade itself keeps its disk through another change made once
// its image has moved, and the record of what that disk was built from.
func TestUpdateKeepsTheDigestOfAMovedImage(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	c, err := config.Parse(strings.Replace(spec, `memory = "4G"`, "memory = \"8G\"\ndisk = \"20G\"", 1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired, existing := resource.FromConfig(c), f.existing()
	for i := range desired {
		if desired[i].Kind == resource.KindVM {
			desired[i].ImageDigest = "sha256:new"
		}
	}
	for i := range existing {
		if existing[i].Kind == resource.KindVM {
			existing[i].ImageDigest = "sha256:old"
		}
	}
	actions := plan.Diff(desired, existing)
	if len(actions) != 1 || actions[0].Op != plan.Update {
		t.Fatalf("actions = %+v", actions)
	}
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if u := read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")); !strings.Contains(u, "\nImageDigest=sha256:old\n") || f.builds != 1 {
		t.Errorf("%d builds, unit:\n%s", f.builds, u)
	}
}

// An update that finds the disk gone builds it from the image as it is now,
// and records that and not what the disk that went was built from.
func TestUpdateThatRebuildsTheDiskRecordsItsImage(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	if err := os.Remove(f.vmFile("disk.raw")); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(strings.Replace(spec, `"4G"`, `"8G"`, 1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired, existing := resource.FromConfig(c), f.existing()
	for i := range desired {
		if desired[i].Kind == resource.KindVM {
			desired[i].ImageDigest = "sha256:new"
		}
	}
	if err := f.a.Apply(context.Background(), plan.Diff(desired, existing)); err != nil {
		t.Fatal(err)
	}
	if u := read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")); !strings.Contains(u, "\nImageDigest=sha256:new\n") {
		t.Errorf("unit:\n%s", u)
	}
}

// A start that is asked for forgets what trouble the VM was in, so it tries
// at once; and so does stopping the VM.
func TestApplyClearsNoteOfTrouble(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	note := filepath.Join(f.root, resource.TroubleFile("lab", "web"))
	leave := func() {
		t.Helper()
		if err := os.WriteFile(note, []byte(`{"since":"2026-12-05T11:00:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(when string) {
		t.Helper()
		if _, err := os.Stat(note); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the note outlived %s: %v", when, err)
		}
	}
	leave()
	f.converge(strings.Replace(spec, "memory = \"4G\"", "memory = \"2G\"", 1))
	gone("an update")

	// A start of a VM that is down, which is what `up` does for one that is
	// waiting out its trouble.
	leave()
	c, err := config.Parse(strings.Replace(spec, "memory = \"4G\"", "memory = \"2G\"", 1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	existing := f.existing()
	for i := range existing {
		existing[i].Active = existing[i].Kind != resource.KindVM
	}
	actions := plan.Diff(resource.FromConfig(c), existing)
	if len(actions) != 1 || actions[0].Op != plan.Start {
		t.Fatalf("actions = %v", actions)
	}
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	gone("a start")

	leave()
	if err := f.a.Down(context.Background(), f.existing()); err != nil {
		t.Fatal(err)
	}
	gone("a down")
}

// One VM that cannot be started does not keep the others from being made.
func TestApplyGoesOnPastAVMThatFails(t *testing.T) {
	f := newFixture(t)
	three := spec + "\n[vm.aaa]\nimage = \"quay.io/example/os:1\"\n\n[vm.zzz]\nimage = \"quay.io/example/os:1\"\n"
	c, err := config.Parse(three, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.sd.failOn = "restart spawnah-lab-vm-aaa"
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil))
	if err == nil || !strings.Contains(err.Error(), "vm.aaa: systemd said no") {
		t.Fatalf("err = %v", err)
	}
	for _, name := range []string{"web", "zzz"} {
		if _, err := os.Stat(filepath.Join(f.unitDir, "spawnah-lab-vm-"+name+".service")); err != nil {
			t.Errorf("vm.%s was not made after vm.aaa failed: %v", name, err)
		}
	}

	f = newFixture(t)
	f.sd.failOn = "restart spawnah-lab-vm-"
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil))
	if err == nil || !strings.Contains(err.Error(), "3 of the plan's actions failed (vm.aaa, vm.web, vm.zzz)") {
		t.Fatalf("err = %v", err)
	}
}

// A VM that could not be moved off a network is still on it, so the network
// is not removed from under it.
func TestFailedVMKeepsItsOldNetwork(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	// On a subnet of its own: one the old network still has goes first.
	moved := strings.NewReplacer("[network.lan]", "[network.dmz]", `networks = ["lan"]`, `networks = ["dmz"]`, "10.50.0.0/24", "10.51.0.0/24").Replace(spec)
	c, err := config.Parse(moved, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	actions := plan.Diff(resource.FromConfig(c), f.existing())
	f.sd.calls = nil
	f.sd.failOn = "restart spawnah-lab-vm-web"
	err = f.a.Apply(context.Background(), actions)
	if err == nil || !strings.Contains(err.Error(), "vm.web") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "spawnah-lab-net-lan.service")); err != nil {
		t.Errorf("the old network went although its VM failed: %v", err)
	}
	for _, call := range f.sd.calls {
		if strings.Contains(call, "net-lan") {
			t.Errorf("the old network was touched: %s", call)
		}
	}
}

// A network renamed with its subnet kept goes before the new one is made, as
// the new bridge cannot have the subnet while the old has it. Its VMs move with
// it; one that fails to is left down, on the old unit, to be moved by the next
// up, which no longer fails at the network for ever.
func TestRenamedNetworkKeepingItsSubnet(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	moved := strings.NewReplacer("[network.lan]", "[network.dmz]", `networks = ["lan"]`, `networks = ["dmz"]`).Replace(spec)
	c, err := config.Parse(moved, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.sd.calls = nil
	f.sd.failOn = "restart spawnah-lab-vm-web"
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil || !strings.Contains(err.Error(), "vm.web") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "spawnah-lab-net-lan.service")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old network is kept, so the new one cannot take its subnet: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "spawnah-lab-net-dmz.service")); err != nil {
		t.Errorf("the new network: %v", err)
	}
	if unit, err := os.ReadFile(filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")); err != nil || !strings.Contains(string(unit), "spawnah-lab-net-lan.service") {
		t.Errorf("the VM that failed to move is not on its old unit: %v\n%s", err, unit)
	}
	failed := slices.Index(f.sd.calls, "restart spawnah-lab-vm-web.service")
	if failed < 0 {
		t.Fatalf("no restart of the VM: %q", f.sd.calls)
	}
	for _, call := range f.sd.calls[failed+1:] {
		if strings.Contains(call, "start spawnah-lab-vm-web") {
			t.Errorf("the VM that failed to move is started again, on a network that is gone: %s", call)
		}
	}
	f.sd.failOn = ""
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err != nil {
		t.Fatalf("the next up: %v", err)
	}
	if got := plan.Diff(resource.FromConfig(c), f.existing()); len(got) != 0 {
		t.Errorf("after the next up: %d actions left", len(got))
	}
}

// A refresh puts the new disk beside the VM's own and records it; the VM is
// not stopped, started or otherwise touched.
func TestRefreshPutsADiskBy(t *testing.T) {
	f := newFixture(t)
	eph := strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\nephemeral = true", 1)
	f.converge(eph)
	newer := filepath.Join(f.root, "newer.raw")
	if err := os.WriteFile(newer, []byte("newer disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.a.Base = func(_ context.Context, _ *resource.VM, mustPull bool) (string, error) {
		if !mustPull {
			t.Error("a refresh settled for the host's copy of the image")
		}
		return newer, nil
	}
	c, err := config.Parse(eph, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired, existing := resource.FromConfig(c), f.existing()
	for i := range desired {
		if desired[i].Kind == resource.KindVM {
			desired[i].ImageDigest = "sha256:new"
		}
	}
	for i := range existing {
		if existing[i].Kind == resource.KindVM {
			existing[i].ImageDigest = "sha256:old"
		}
	}
	actions := plan.Diff(desired, existing)
	if len(actions) != 1 || actions[0].Op != plan.Refresh {
		t.Fatalf("actions = %v", actions)
	}
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sd.calls, ", "); got != "reload" {
		t.Errorf("systemd calls = %s; want only a reload", got)
	}
	if read(t, f.vmFile("disk.raw")) != "base disk" || read(t, f.vmFile("disk.next")) != "newer disk" {
		t.Error("the VM's own disk changed, or the new one is not waiting")
	}
	unit := read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service"))
	if !strings.Contains(unit, "\nImageDigest=sha256:new\n") || !strings.Contains(unit, "\nBase=newer\n") {
		t.Errorf("the unit does not record the new disk:\n%s", unit)
	}
	if again := plan.Diff(desired, f.existing()); len(again) != 0 {
		t.Errorf("planned again: %v", again)
	}

	// One that is still ephemeral takes it at its next start and no sooner:
	// an update makes its changes under a running VM.
	f.converge(strings.Replace(eph, `memory = "4G"`, `memory = "8G"`, 1))
	if read(t, f.vmFile("disk.raw")) != "base disk" || read(t, f.vmFile("disk.next")) != "newer disk" {
		t.Error("an update took the waiting disk from under a running VM")
	}

	// A waiting disk is taken when the VM stops being ephemeral, since nothing
	// would take it later.
	f.converge(spec)
	if read(t, f.vmFile("disk.raw")) != "newer disk" {
		t.Error("the waiting disk was not taken when the VM stopped being ephemeral")
	}
	if _, err := os.Stat(f.vmFile("disk.next")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a disk is still waiting for a VM that will never take it: %v", err)
	}
}

// A refresh of a VM that is not running starts it, as the plan would have
// had nothing else been due.
func TestRefreshStartsAStoppedVM(t *testing.T) {
	f := newFixture(t)
	eph := strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\nephemeral = true", 1)
	f.converge(eph)
	c, err := config.Parse(eph, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired, existing := resource.FromConfig(c), f.existing()
	for i := range desired {
		if desired[i].Kind == resource.KindVM {
			desired[i].ImageDigest = "sha256:new"
			existing[i].ImageDigest = "sha256:old"
			existing[i].Active = false
		}
	}
	actions := plan.Diff(desired, existing)
	if len(actions) != 1 || actions[0].Op != plan.Refresh {
		t.Fatalf("actions = %v", actions)
	}
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sd.calls, ", "); got != "reload, enable spawnah-lab-vm-web.service, start spawnah-lab-vm-web.service" {
		t.Errorf("systemd calls = %s", got)
	}
}

// One that down or stop stopped stays stopped for a refresh, which a timer
// runs, and is started by up.
func TestRefreshLeavesAVMStoppedOnPurposeStopped(t *testing.T) {
	for _, c := range []struct {
		leave bool
		want  string
	}{
		{true, "reload"},
		{false, "reload, enable spawnah-lab-vm-web.service, start spawnah-lab-vm-web.service"},
	} {
		f := newFixture(t)
		eph := strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\nephemeral = true", 1)
		f.converge(eph)
		cfg, err := config.Parse(eph, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		desired, existing := resource.FromConfig(cfg), f.existing()
		for i := range desired {
			if desired[i].Kind == resource.KindVM {
				desired[i].ImageDigest = "sha256:new"
				existing[i].ImageDigest = "sha256:old"
				existing[i].Active = false
				existing[i].Disabled = true
			}
		}
		actions := plan.Diff(desired, existing)
		if len(actions) != 1 || actions[0].Op != plan.Refresh {
			t.Fatalf("actions = %v", actions)
		}
		f.sd.calls = nil
		f.a.LeaveStopped = c.leave
		if err := f.a.Apply(context.Background(), actions); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(f.sd.calls, ", "); got != c.want {
			t.Errorf("leave %v: systemd calls = %s", c.leave, got)
		}
	}
}

// One that is started by hand gets its new disk and stays stopped.
func TestRefreshLeavesAStoppedManualVMStopped(t *testing.T) {
	f := newFixture(t)
	eph := strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\nephemeral = true\nautostart = false", 1)
	f.converge(eph)
	c, err := config.Parse(eph, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired, existing := resource.FromConfig(c), f.existing()
	for i := range desired {
		if desired[i].Kind == resource.KindVM {
			desired[i].ImageDigest = "sha256:new"
			existing[i].ImageDigest = "sha256:old"
			existing[i].Active = false
		}
	}
	actions := plan.Diff(desired, existing)
	if len(actions) != 1 || actions[0].Op != plan.Refresh {
		t.Fatalf("actions = %v", actions)
	}
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sd.calls, ", "); got != "reload" {
		t.Errorf("systemd calls = %s", got)
	}
}

// A file that will not decrypt as its credential stops `up` before the VM
// that runs now is touched: at its next start systemd would refuse it.
func TestEncryptedFileIsTriedBeforeAnyChange(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	dir := t.TempDir()
	for _, name := range []string{"key.cred", "pat.cred", "mint"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sealed := spec + "[vm.web.inject.credentials]\n\"app.key\" = \"" + dir + "/key.cred\"\n" +
		"[vm.web.inject.secrets]\n\"gh.pat\" = \"" + dir + "/pat.cred\"\n" +
		"[vm.web.inject.credential_commands]\n\"runner.token\" = [\"" + dir + "/mint\"]\n"
	c, err := config.Parse(sealed, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var tried []string
	f.a.Decrypts = func(_ context.Context, name, path string) error {
		tried = append(tried, name+"="+filepath.Base(path))
		if name == "gh.pat" {
			return errors.New("embedded name does not match")
		}
		return nil
	}
	f.sd.calls = nil
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), `does not decrypt as "gh.pat"`) || len(f.sd.calls) != 0 {
		t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
	}
	if got := strings.Join(tried, " "); got != "app.key=key.cred gh.pat=pat.cred" {
		t.Errorf("tried %s", got)
	}
}

// A VM that had a data disk and has none now is not given an empty one: the
// disk is more likely unmounted than gone.
func TestMissingDataDiskIsNotMadeAgain(t *testing.T) {
	f := newFixture(t)
	withData := strings.Replace(spec, "memory = \"4G\"", "memory = \"4G\"\ndata = \"64M\"", 1)
	f.converge(withData)
	data := filepath.Join(f.root, resource.DataPath("lab", "web"))
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(strings.Replace(withData, "memory = \"4G\"", "memory = \"2G\"", 1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.sd.calls = nil
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "is not there, and the VM had one") || len(f.sd.calls) != 0 {
		t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
	}
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an empty disk was made in its place: %v", err)
	}
	// Nor for a VM made before records were kept, which has only its unit's
	// spec to say that it had a disk.
	record := filepath.Join(f.root, resource.DataRecord("lab", "web"))
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "is not there, and the VM had one") {
		t.Fatalf("with no record: %v", err)
	}
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Nor after `data` was taken out of the spec and put back: the record
	// that it has a disk is not the unit's, and is still there.
	f.converge(spec)
	c, err = config.Parse(withData, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "is not there, and the VM had one") {
		t.Fatalf("after data was dropped and put back: %v", err)
	}
	// Deleting the VM takes the record with the disk, and one made anew
	// then gets its disk.
	f.converge("project = \"lab\"\n")
	f.converge(withData)
	if _, err := os.Stat(data); err != nil {
		t.Errorf("a VM made anew did not get a data disk: %v", err)
	}
	f2 := newFixture(t)
	f2.converge(spec)
	f2.converge(withData)
	if _, err := os.Stat(filepath.Join(f2.root, resource.DataPath("lab", "web"))); err != nil {
		t.Errorf("a VM given a data disk for the first time did not get it: %v", err)
	}
}

// A credential command's program that someone other than root could change
// is refused before anything is touched.
func TestUnsafeCredentialProgramStopsBeforeAnyChange(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	prog := filepath.Join(t.TempDir(), "mint")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(spec+"[vm.web.inject.credential_commands]\n\"runner.token\" = [\""+prog+"\"]\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.a.SafeProgram = func(path string) error {
		if path != prog {
			t.Errorf("asked about %s", path)
		}
		return errors.New("a user other than root can change it")
	}
	f.sd.calls = nil
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), `credential "runner.token": a user other than root can change it`) || len(f.sd.calls) != 0 {
		t.Fatalf("err = %v, systemd calls = %q", err, f.sd.calls)
	}
}

// A running unit that was only kept from starting at boot is enabled, and
// nothing else is done to it.
func TestEnableLeavesARunningVMAlone(t *testing.T) {
	f := newFixture(t)
	f.converge(spec)
	existing := f.existing()
	for i := range existing {
		existing[i].Active = true
		existing[i].Disabled = existing[i].Kind == resource.KindVM
	}
	c, err := config.Parse(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	actions := plan.Diff(resource.FromConfig(c), existing)
	f.sd.calls, f.builds = nil, 0
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sd.calls, ", "); len(actions) != 1 || got != "enable spawnah-lab-vm-web.service" || f.builds != 0 {
		t.Errorf("%d actions, systemd calls = %q, builds = %d", len(actions), got, f.builds)
	}
}

func TestOtherSecureBootKeysStartNewVariables(t *testing.T) {
	f := newFixture(t)
	keys := filepath.Join(t.TempDir(), "keys.fd")
	if err := os.WriteFile(keys, []byte("keys"), 0o600); err != nil {
		t.Fatal(err)
	}
	own := strings.Replace(spec, "memory = \"4G\"\n", "memory = \"4G\"\nsecure_boot = true\nsecure_boot_vars = \""+keys+"\"\n", 1)
	vars := func() string {
		t.Helper()
		found, err := filepath.Glob(f.vmFile("efi-vars-own-*"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(found, " ")
	}
	sum := func() string {
		t.Helper()
		c, err := config.Parse(own, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return unit.OwnVars(c.VMs["web"].SecureBootVarsSum)
	}

	f.converge(own)
	// vmspawn makes the variables at the VM's first start.
	first := f.vmFile(sum())
	if err := os.WriteFile(first, []byte("vars"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.converge(own)
	if vars() != first {
		t.Fatalf("variables = %q; want %q", vars(), first)
	}

	// Other keys in the file: the VM is restarted, and the variables that
	// hold the old keys go.
	if err := os.WriteFile(keys, []byte("other keys"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.vmFile("disk.raw"), []byte("guest wrote this"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.converge(own)
	if got := strings.Join(f.sd.calls, ", "); !strings.Contains(got, "restart spawnah-lab-vm-web.service") {
		t.Errorf("systemd calls: %s", got)
	}
	if vars() != "" {
		t.Errorf("variables with the old keys are still there: %s", vars())
	}
	if !strings.Contains(read(t, filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")), sum()) {
		t.Error("the unit does not name variables for the new keys")
	}
	if read(t, f.vmFile("disk.raw")) != "guest wrote this" {
		t.Error("other keys replaced the disk")
	}
}

func TestVMThatIsNotStartedByUp(t *testing.T) {
	f := newFixture(t)
	manual := strings.Replace(spec, "memory = \"4G\"\n", "memory = \"4G\"\nautostart = false\n", 1)
	f.converge(manual)
	want := "reload, enable spawnah-lab-net-lan.service, restart spawnah-lab-net-lan.service, " +
		"reload, disable spawnah-lab-vm-web.service"
	if got := strings.Join(f.sd.calls, ", "); got != want {
		t.Errorf("systemd calls:\n got %s\nwant %s", got, want)
	}
	if read(t, f.vmFile("disk.raw")) != "base disk" {
		t.Error("the VM has no disk")
	}
	c, err := config.Parse(manual, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	existing := f.existing()
	for i := range existing {
		vm := existing[i].Kind == resource.KindVM
		existing[i].Active, existing[i].Disabled = !vm, vm
	}
	if actions := plan.Diff(resource.FromConfig(c), existing); len(actions) != 0 {
		t.Errorf("plan for a stopped VM that is not started by up: %d actions", len(actions))
	}
	// A change to one that runs, started by hand, restarts it; it stays
	// kept from boot.
	f.converge(strings.Replace(manual, `memory = "4G"`, `memory = "8G"`, 1))
	if got := strings.Join(f.sd.calls, ", "); got != "reload, disable spawnah-lab-vm-web.service, restart spawnah-lab-vm-web.service" {
		t.Errorf("systemd calls: %s", got)
	}
	f.converge(spec)
	if got := strings.Join(f.sd.calls, ", "); got != "reload, enable spawnah-lab-vm-web.service, restart spawnah-lab-vm-web.service" {
		t.Errorf("systemd calls: %s", got)
	}
}

func TestDiskFromAFile(t *testing.T) {
	f := newFixture(t)
	old := filepath.Join(t.TempDir(), "old.qcow2")
	if err := os.WriteFile(old, []byte("qcow2"), 0o600); err != nil {
		t.Fatal(err)
	}
	from := strings.Replace(spec, `image = "quay.io/example/os:1"`, `disk_from = "`+old+`"`, 1)
	f.converge(from)
	if f.builds != 0 || len(f.converts) != 1 || f.converts[0] != old {
		t.Fatalf("builds %d, converts %v", f.builds, f.converts)
	}
	disk := f.vmFile("disk.raw")
	info, err := os.Stat(disk)
	if err != nil {
		t.Fatal(err)
	}
	// Grown to the spec's size, and root's alone.
	if info.Size() != 10<<30 || info.Mode().Perm() != 0o600 {
		t.Errorf("disk is %d bytes, mode %v", info.Size(), info.Mode().Perm())
	}
	f.converge(from)
	if len(f.converts) != 1 {
		t.Errorf("the disk was copied again: %v", f.converts)
	}
	// A spec naming a file that is not there is refused as it is read.
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(strings.Replace(from, old, filepath.Join(t.TempDir(), "x"), 1), t.TempDir())
	if err == nil {
		t.Fatalf("a spec naming a file that is not there parsed: %+v", c)
	}
}

// An imported disk is copied as a file named in disk_from is, and one not
// imported stops the VM being made before anything is done.
func TestDiskImport(t *testing.T) {
	f := newFixture(t)
	digest := "sha256:" + strings.Repeat("ab", 32)
	spec := strings.Replace(spec, `image = "quay.io/example/os:1"`, `disk_import = "`+digest+`"`, 1)
	c, err := config.Parse(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil)); err == nil || !strings.Contains(err.Error(), "has been imported") {
		t.Fatalf("not imported: %v", err)
	}
	if len(f.sd.calls) != 0 || len(f.converts) != 0 {
		t.Fatalf("something was done: %v, %v", f.sd.calls, f.converts)
	}
	stored := filepath.Join(f.root, image.ImportDir, strings.TrimPrefix(digest, "sha256:")+".qcow2")
	if err := os.MkdirAll(filepath.Dir(stored), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte("qcow2"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.converge(spec)
	if f.builds != 0 || len(f.converts) != 1 || f.converts[0] != stored {
		t.Fatalf("builds %d, converts %v", f.builds, f.converts)
	}
	if info, err := os.Stat(f.vmFile("disk.raw")); err != nil || info.Size() != 10<<30 {
		t.Errorf("disk: %v, %v", info, err)
	}
}

func TestContainer(t *testing.T) {
	f := newFixture(t)
	ct := "project = \"lab\"\n[container.mqtt]\nimage = \"example.com/mqtt:1\"\n"
	f.converge(ct)
	if got := strings.Join(f.sd.calls, ", "); got != "reload, enable spawnah-lab-ct-mqtt.service, restart spawnah-lab-ct-mqtt.service" {
		t.Errorf("systemd calls: %s", got)
	}
	if f.builds != 0 || f.unpacks != 1 {
		t.Errorf("builds %d, unpacks %d", f.builds, f.unpacks)
	}
	// The unit runs the image as its configuration says, from the tree, and
	// records which tree.
	unitFile := filepath.Join(f.unitDir, "spawnah-lab-ct-mqtt.service")
	content, err := os.ReadFile(unitFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--directory=" + filepath.Join(f.root, "trees/tree1/rootfs") + " --volatile=overlay ",
		" --chdir=/srv ", " -- /bin/app\n", "\nBase=tree1\n"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("unit lacks %q:\n%s", want, content)
		}
	}
	if len(f.converge(ct)) != 0 {
		t.Error("applying twice is not a no-op")
	}
	// A tag that has moved restarts it on the image as it now is.
	existing := f.existing()
	existing[0].ImageDigest = "sha256:1"
	c, err := config.Parse(ct, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired := resource.FromConfig(c)
	desired[0].ImageDigest = "sha256:2"
	f.digest = "sha256:2"
	actions := plan.Diff(desired, existing)
	if len(actions) != 1 || actions[0].Op != plan.Update || actions[0].Destructive() || actions[0].Changes[0] != "image (example.com/mqtt:1 has moved, sha256:1 to sha256:2)" {
		t.Fatalf("actions = %+v", actions)
	}
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(unitFile); !strings.Contains(string(content), "trees/tree2/rootfs") ||
		!strings.Contains(string(content), "ImageDigest=sha256:2\n") || !f.mustPull {
		t.Errorf("not moved to the new image (must pull %t):\n%s", f.mustPull, content)
	}
	// A change made while the registry cannot be asked keeps the digest on
	// record, the image being the same.
	offline, err := config.Parse(ct+"env = { A = \"1\" }\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(offline), f.existing())); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(unitFile); !strings.Contains(string(content), "ImageDigest=sha256:2\n") || !strings.Contains(string(content), "--setenv=A=1") {
		t.Errorf("digest lost offline:\n%s", content)
	}
	// One whose unpacked image has gone while it was stopped gets it back.
	if err := os.RemoveAll(filepath.Join(f.root, "trees", "tree2")); err != nil {
		t.Fatal(err)
	}
	existing = f.existing()
	existing[0].Active = false
	before := f.unpacks
	f.sd.calls = nil
	actions = plan.Diff(resource.FromConfig(offline), existing)
	if len(actions) != 1 || actions[0].Op != plan.Start {
		t.Fatalf("actions = %+v", actions)
	}
	if err := f.a.Apply(context.Background(), actions); err != nil {
		t.Fatal(err)
	}
	if f.unpacks != before+1 || !strings.Contains(strings.Join(f.sd.calls, ", "), "restart spawnah-lab-ct-mqtt.service") {
		t.Errorf("unpacks %d, calls %v", f.unpacks-before, f.sd.calls)
	}
	// Removed: only its unit goes, and no network is taken down for it.
	f.converge("project = \"lab\"\n")
	if got := strings.Join(f.sd.calls, ", "); got != "stop spawnah-lab-ct-mqtt.service, disable spawnah-lab-ct-mqtt.service, reload" {
		t.Errorf("systemd calls: %s", got)
	}
	if len(f.downs) != 0 {
		t.Errorf("networks taken down: %v", f.downs)
	}
	// What it needs is looked for: on the host before anything is done, in
	// the image once it is unpacked.
	for _, tc := range []struct{ extra, want string }{
		{"binds = [\"/no/such:/x\"]\n", "binds: /no/such is not there"},
		{"user = \"mqtt\"\n", "user mqtt: example.com/mqtt:1 has no getent"},
	} {
		c, err := config.Parse(ct+tc.extra, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v; want %q", tc.extra, err, tc.want)
		}
	}
	f.getent = true
	f.converge(ct + "user = \"mqtt\"\n")
}

// Credentials only root in the container can read are refused for a program
// that runs as another user, but not for one that is root by another name, nor
// for a container that was there and runs so already.
func TestContainerCredentialsNeedRoot(t *testing.T) {
	f := newFixture(t)
	f.getent = true
	tree := f.a.Tree
	imageUser, passwd := "", "root:x:0:0::/:/bin/sh\nadmin:x:0:0::/:/bin/sh\napp:x:1000:1000::/:/bin/sh\n"
	f.a.Tree = func(ctx context.Context, name string, mustPull bool) (image.Tree, string, error) {
		t, root, err := tree(ctx, name, mustPull)
		t.Config.User = imageUser
		if err == nil {
			err = os.MkdirAll(filepath.Join(root, "etc"), 0o755)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(root, "etc/passwd"), []byte(passwd), 0o644)
		}
		return t, root, err
	}
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ct := "project = \"lab\"\n[container.app]\nimage = \"example.com/app:1\"\n"
	creds := "credentials = { key = \"" + key + "\" }\n"
	path := filepath.Join(f.unitDir, "spawnah-lab-ct-app.service")
	for _, tc := range []struct{ image, user, want string }{
		{"", "", ""},
		{"0", "", ""},
		{"root:root", "", ""},
		{"admin", "", ""},
		{"", "00", ""},
		{"app", "root", ""},
		// Not known here: it is nspawn that looks it up.
		{"", "other", ""},
		{"app", "", "credentials: the image's user app cannot read them"},
		{"1000:1000", "", "credentials: the image's user 1000 cannot read them"},
		{"", "app", "credentials: user app cannot read them"},
		{"", "4711", "credentials: user 4711 cannot read them"},
	} {
		imageUser = tc.image
		extra := creds
		if tc.user != "" {
			extra += "user = \"" + tc.user + "\"\n"
		}
		c, err := config.Parse(ct+extra, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		f.sd.calls = nil
		err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) ||
			!strings.Contains(hint.Of(err), "env_files") || len(f.sd.calls) != 0) {
			t.Errorf("image's user %q, user %q: %v (%q), systemd calls %q; want %q", tc.image, tc.user, err, hint.Of(err), f.sd.calls, tc.want)
		}
	}

	// One without credentials is as it was.
	imageUser = "app"
	f.converge(ct)
	// Given them, it is refused, and what runs is left alone.
	c, err := config.Parse(ct+creds, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	was := read(t, path)
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil || len(f.sd.calls) != 0 || read(t, path) != was {
		t.Errorf("given credentials: %v, systemd calls %q", err, f.sd.calls)
	}
	// One an older spawnah made with them goes on, though its image moves or
	// its spec changes, and is told.
	spaced := filepath.Join(t.TempDir(), "my key")
	if err := os.WriteFile(spaced, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, arg := range map[string]string{
		key:    " --load-credential=key:" + key,
		spaced: ` "--load-credential=key:` + spaced + `"`,
	} {
		if err := os.WriteFile(path, []byte(strings.Replace(was, " --chdir=/srv ", " --chdir=/srv"+arg+" ", 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		var said []string
		f.a.Logf = func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }
		f.converge(ct + "credentials = { key = \"" + file + "\" }\nmemory = \"64M\"\n")
		if !strings.Contains(read(t, path), arg+" ") {
			t.Errorf("no%s in the unit:\n%s", arg, read(t, path))
		}
		if !slices.ContainsFunc(said, func(s string) bool {
			return strings.Contains(s, "container.app: credentials: the image's user app cannot read them")
		}) {
			t.Errorf("%s: not told: %q", file, said)
		}
	}
	// But not one whose new image is what no longer runs as root.
	imageUser = ""
	f.converge(ct + creds)
	imageUser = "app"
	c, err = config.Parse(ct+creds+"memory = \"64M\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil {
		t.Error("an image that no longer runs as root is taken")
	}
}

// A container that fails does not stop the VMs after it.
func TestFailedContainerDoesNotStopTheRest(t *testing.T) {
	f := newFixture(t)
	f.sd.failOn = "restart spawnah-lab-ct-aaa"
	withCt := spec + "\n[container.aaa]\nimage = \"x\"\n"
	c, err := config.Parse(withCt, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil)); err == nil {
		t.Fatal("no error for the container that failed")
	}
	if !strings.Contains(strings.Join(f.sd.calls, ", "), "restart spawnah-lab-vm-web.service") {
		t.Errorf("the VM after it was not made: %v", f.sd.calls)
	}
}

// A VM this host's vmspawn cannot run is refused before anything of it is
// written, and the others are still made.
func TestVMSpawnRefusesOnlyThatVM(t *testing.T) {
	f := newFixture(t)
	f.a.VMSpawn = func(v *resource.VM) error {
		if v.Ephemeral {
			return errors.New("this host's systemd-vmspawn has no --ephemeral")
		}
		return nil
	}
	c, err := config.Parse(spec+"\n[vm.eph]\nimage = \"quay.io/example/os:1\"\nephemeral = true\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
	if err == nil || !strings.Contains(err.Error(), "vm.eph") || !strings.Contains(err.Error(), "--ephemeral") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")); err != nil {
		t.Error("vm.web was not made")
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "spawnah-lab-vm-eph.service")); !errors.Is(err, os.ErrNotExist) {
		t.Error("vm.eph's unit was written")
	}
	if _, err := os.Stat(filepath.Join(f.root, resource.VMDir("lab", "eph"))); !errors.Is(err, os.ErrNotExist) {
		t.Error("vm.eph's directory was made")
	}
}

// A network whose bridge name clashes with another project's is not made:
// it would take that project's bridge as its own.
func TestBridgeNameClash(t *testing.T) {
	old := bridgeName
	t.Cleanup(func() { bridgeName = old })
	bridgeName = func(project, network string) string {
		if network == "victim" || network == "clash" {
			return "sp-same"
		}
		return old(project, network)
	}
	f := newFixture(t)
	other := `project = "other"
[network.victim]
subnet = "10.60.0.0/24"
`
	c, err := config.Parse(other, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), nil)); err != nil {
		t.Fatal(err)
	}
	c, err = config.Parse(`project = "lab"
[network.clash]
mode = "switch"
[network.fine]
mode = "switch"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Found with the plan's other problems, before anything is done.
	clash := plan.Diff(resource.FromConfig(c), f.existing())
	if problems, _ := f.a.Check(context.Background(), clash); len(problems) != 1 || problems[0].ID != "network.clash" || hint.Of(problems[0]) == "" {
		t.Errorf("check: %v", problems)
	}
	calls := len(f.sd.calls)
	err = f.a.Apply(context.Background(), clash)
	if err == nil || !strings.Contains(err.Error(), "another network's on this host") || strings.Contains(err.Error(), "victim") {
		t.Fatalf("clash: %v", err)
	}
	if len(f.sd.calls) != calls {
		t.Errorf("something was done first: %q", f.sd.calls[calls:])
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, resource.UnitName("lab", resource.KindNetwork, "clash"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the clashing network's unit was written: %v", err)
	}
	// The same network again is no clash with itself.
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())[1:]); err != nil {
		t.Errorf("fine: %v", err)
	}

	// A clashing unit already on the host, from before the check: an update
	// or a start of it is refused as well.
	bridgeName = old
	c, err = config.Parse(`project = "lab"
[network.clash]
subnet = "10.61.0.0/24"
[network.fine]
mode = "switch"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err != nil {
		t.Fatal(err)
	}
	bridgeName = func(project, network string) string {
		if network == "victim" || network == "clash" {
			return "sp-same"
		}
		return old(project, network)
	}
	c, err = config.Parse(`project = "lab"
[network.clash]
subnet = "10.62.0.0/24"
[network.fine]
mode = "switch"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	actions := plan.Diff(resource.FromConfig(c), f.existing())
	if len(actions) != 1 || actions[0].Op != plan.Update {
		t.Fatalf("actions %v", actions)
	}
	if err := f.a.Apply(context.Background(), actions); err == nil || !strings.Contains(err.Error(), "another network's on this host") {
		t.Errorf("update of a clashing network: %v", err)
	}
}

// An update systemd did not take up leaves the old unit, which is what still
// runs: the next plan has the update to do again, not "no changes".
func TestFailedUpdateIsPlannedAgain(t *testing.T) {
	for _, step := range []string{"reload", "enable spawnah-lab-vm-web", "restart spawnah-lab-vm-web"} {
		f := newFixture(t)
		f.converge(spec)
		path := filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")
		before := read(t, path)
		c, err := config.Parse(strings.Replace(spec, `memory = "4G"`, `memory = "8G"`, 1), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		f.sd.failOn = step
		err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
		if err == nil {
			t.Fatalf("%s: no error", step)
		}
		// A reload that fails fails again for the old unit: that is said.
		if put := strings.Contains(err.Error(), "putting back the unit it replaces"); put != (step == "reload") {
			t.Errorf("%s: err = %v", step, err)
		}
		if got := read(t, path); got != before {
			t.Errorf("%s: the new unit was left in place:\n%s", step, got)
		}
		f.sd.failOn = ""
		again := plan.Diff(resource.FromConfig(c), f.existing())
		if !slices.ContainsFunc(again, func(a plan.Action) bool { return a.ID() == "vm.web" && a.Op == plan.Update }) {
			t.Errorf("%s: not planned again: %+v", step, again)
		}
	}
}

// What is wrong with a container's env_files is said before anything is
// done, without what is in them; an encrypted one is looked at by
// systemd-creds under the variable's name.
func TestContainerEnvFiles(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var decrypted []string
	f.a.Decrypts = func(_ context.Context, name, path string) error {
		decrypted = append(decrypted, name+" "+path)
		return nil
	}
	ct := func(path string) string {
		return "project = \"lab\"\n[container.db]\nimage = \"example.com/db:1\"\nenv_files = { PW = \"" + path + "\" }\n"
	}
	for path, want := range map[string]string{
		filepath.Join(dir, "none"):   "env_files.PW: " + dir + "/none is not a file that is there",
		dir:                          "is not a file that is there",
		file("nul", "hunter\x002\n"): "has a NUL byte",
	} {
		c, err := config.Parse(ct(path), dir)
		if err != nil {
			t.Fatal(err)
		}
		err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
		if err == nil || !strings.Contains(err.Error(), want) || hint.Of(err) == "" || strings.Contains(err.Error(), "hunter") {
			t.Errorf("%s: err = %v; want %q", path, err, want)
		}
	}
	if len(f.sd.calls) != 0 {
		t.Errorf("systemd was called: %v", f.sd.calls)
	}
	f.converge(ct(file("pw", "hunter2\n")))
	unit, err := os.ReadFile(filepath.Join(f.unitDir, "spawnah-lab-ct-db.service"))
	if err != nil || strings.Contains(string(unit), "hunter") {
		t.Errorf("err %v, unit:\n%s", err, unit)
	}
	if len(decrypted) != 0 {
		t.Errorf("a plain file was decrypted: %v", decrypted)
	}
	cred := file("pw.cred", "\x00")
	f.converge(ct(cred))
	if len(decrypted) != 1 || decrypted[0] != "PW "+cred {
		t.Errorf("decrypted = %v", decrypted)
	}
}
