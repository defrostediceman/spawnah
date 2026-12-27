// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
image = "quay.io/fedora/fedora-bootc:45"
memory = "4G"
networks = ["lan"]
`

type fakeState struct {
	stopped    map[string]bool
	activating map[string]bool
	failed     map[string]bool
	disabled   map[string]bool
	health     map[string]string
	detail     map[string]string
	calls      []string
	// failOn, if set, fails the call it is, such as "stop UNIT".
	failOn string
}

func (s *fakeState) Health(_ context.Context, unit string) (int, []credFailure) {
	return parseHealth(s.health[unit])
}

func (s *fakeState) Detail(ctx context.Context, unit string) unitDetail {
	if shown, ok := s.detail[unit]; ok {
		return parseDetail(shown)
	}
	return unitDetail{active: s.State(ctx, unit), result: "success", lastStart: "1"}
}

func (s *fakeState) Disabled(_ context.Context, unit string) bool { return s.disabled[unit] }
func (s *fakeState) DaemonReload(context.Context) error           { return nil }
func (s *fakeState) Enable(_ context.Context, u string) error     { return s.do("enable", u) }
func (s *fakeState) Disable(_ context.Context, u string) error    { return s.do("disable", u) }
func (s *fakeState) Start(_ context.Context, u string) error      { return s.do("start", u) }
func (s *fakeState) Restart(_ context.Context, u string) error    { return s.do("restart", u) }
func (s *fakeState) Stop(_ context.Context, u string) error       { return s.do("stop", u) }

func (s *fakeState) do(verb, unit string) error {
	s.calls = append(s.calls, verb+" "+unit)
	if s.failOn == verb+" "+unit {
		return errors.New("systemd said no")
	}
	return nil
}
func (s *fakeState) State(_ context.Context, unit string) string {
	if s.failed[unit] {
		return "failed"
	}
	if s.stopped[unit] {
		return "inactive"
	}
	if s.activating[unit] {
		return "activating"
	}
	return "active"
}

type fixture struct {
	t        *testing.T
	dir      string
	specPath string
	env      env
	out      *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	dir := t.TempDir()
	out := &bytes.Buffer{}
	f := &fixture{
		t: t, dir: dir, specPath: filepath.Join(dir, "spawnah.toml"), out: out,
		env: env{
			stdin: strings.NewReader(""), stdout: out, stderr: out,
			unitDir: filepath.Join(dir, "system"), dataRoot: filepath.Join(dir, "root"), systemd: &fakeState{}, bin: "/usr/local/bin/spawnah",
			netDown: func(string, string) error { return nil },
		},
	}
	if err := os.MkdirAll(f.env.unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.writeSpec(spec)
	return f
}

func (f *fixture) writeSpec(s string) {
	f.t.Helper()
	if err := os.WriteFile(f.specPath, []byte(s), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) install() {
	f.t.Helper()
	c, err := config.Load(f.specPath)
	if err != nil {
		f.t.Fatal(err)
	}
	o := unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir}
	for _, r := range resource.FromConfig(c) {
		if r.Container != nil && r.Container.Run == nil {
			r.Container.Run = &resource.Run{}
		}
		file := unit.Render(r, o)
		if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) plan() (int, string) {
	f.out.Reset()
	code := run(f.env, []string{"plan", "-f", f.specPath})
	return code, f.out.String()
}

func TestPlanLifecycle(t *testing.T) {
	f := newFixture(t)

	code, out := f.plan()
	if code != exitChanges || !strings.Contains(out, "Plan: 2 to create.") {
		t.Fatalf("empty host: code %d\n%s", code, out)
	}

	f.install()
	if code, out := f.plan(); code != exitOK || !strings.Contains(out, "No changes") {
		t.Fatalf("after install: code %d\n%s", code, out)
	}

	f.writeSpec(strings.Replace(spec, `memory = "4G"`, `memory = "8G"`, 1))
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "~ vm.web  update: memory (") || !strings.Contains(out, "1 to update") {
		t.Fatalf("memory change: code %d\n%s", code, out)
	}

	f.writeSpec(strings.Replace(spec, `memory = "4G"`, `disk = "8G"`, 1))
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "-/+ vm.web  replace: disk, memory (") {
		t.Fatalf("smaller disk: code %d\n%s", code, out)
	}
	f.writeSpec(strings.Replace(spec, `memory = "4G"`, `disk = "40G"`, 1))
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "~ vm.web  update: disk (10G to 40G), memory (restarts the VM, disk kept)") {
		t.Fatalf("larger disk: code %d\n%s", code, out)
	}

	f.writeSpec("project = \"lab\"\n")
	code, out = f.plan()
	if code != exitError || !strings.Contains(out, "2 to delete") || !strings.Contains(out, "\nthe spec defines no resources, but project \"lab\" has 2 on this host\n") {
		t.Fatalf("emptied spec: code %d\n%s", code, out)
	}
	if strings.Index(out, "vm.web") > strings.Index(out, "network.lan") {
		t.Errorf("vm must be deleted before its network:\n%s", out)
	}
}

// dateNetwork puts a network's unit back to what v0.21.0 wrote.
func (f *fixture) dateNetwork(name string) {
	f.t.Helper()
	path := filepath.Join(f.env.unitDir, name)
	content, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	old, _, _ := strings.Cut(strings.NewReplacer("StartLimitIntervalSec=600\nStartLimitBurst=6\n", "",
		"RestartSec=1\nRestartSteps=5\nRestartMaxDelaySec=8\n", "").Replace(string(content)), "Sum=")
	if err := os.WriteFile(path, []byte(old+"Sum="+host.Sum(old)+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// What the release before wrote is shown and written again once, by up or by a
// refresh, which may be all that ever runs on a host, and with nothing
// restarted.
func TestUpgradedNetworkUnit(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec(strings.Replace(spec, `networks = ["lan"]`, "networks = [\"lan\"]\nephemeral = true\nlabels = { role = \"ci\" }", 1))
	const update = "   ~ network.lan  update: unit file (as this version of spawnah writes it, with no restart)\n\nPlan: 1 to update.\n"
	for _, args := range [][]string{{"up"}, {"up", "-l", "role=ci"}, {"refresh"}, {"refresh", "-l", "role=ci"}} {
		name, only := args[0], args[1:]
		f.install()
		f.dateNetwork("spawnah-lab-net-lan.service")
		if code, out, calls := f.do(append([]string{"plan", "-f", f.specPath}, only...)...); code != exitChanges || out != update || len(calls) != 0 {
			t.Errorf("plan %q: code %d, %q\n%s", only, code, calls, out)
		}
		if code, out, calls := f.do(append([]string{name, "-f", f.specPath}, only...)...); code != exitOK || !strings.Contains(out, update) || len(calls) != 0 {
			t.Errorf("%q: code %d, %q\n%s", args, code, calls, out)
		}
		if code, out := f.plan(); code != exitOK {
			t.Errorf("plan after %q: code %d\n%s", args, code, out)
		}
		if code, out, _ := f.do("refresh", "-f", f.specPath); code != exitOK || strings.Contains(out, "network.lan") || strings.Contains(out, "left for spawnah up") {
			t.Errorf("refresh after %q: code %d\n%s", args, code, out)
		}
	}
	// So is one that is down, and up is left to start it.
	f.install()
	f.dateNetwork("spawnah-lab-net-lan.service")
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-net-lan.service": true}
	if code, out, calls := f.do("refresh", "-f", f.specPath); code != exitOK || len(calls) != 0 || !strings.Contains(out, update) || !strings.Contains(out, "1 other change(s) are left for spawnah up") {
		t.Errorf("refresh, of one that is down: code %d, %q\n%s", code, calls, out)
	}
	if code, out := f.plan(); code != exitChanges || strings.Contains(out, "unit file") || !strings.Contains(out, "network.lan  start (stopped)") {
		t.Errorf("plan after the refresh of one that is down: code %d\n%s", code, out)
	}
}

// So is the unit of a VM with a data disk, one that is not there now included:
// that VM most of all.
func TestUpgradedDataDiskUnit(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec(spec + "data = \"1G\"\n")
	const update = "   ~ vm.web  update: unit file (as this version of spawnah writes it, with no restart)\n\nPlan: 1 to update.\n"
	path := filepath.Join(f.env.unitDir, "spawnah-lab-vm-web.service")
	date := func() {
		t.Helper()
		f.install()
		now, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		old, _, _ := strings.Cut(strings.Replace(string(now), "::read-only=no,create=open ", "::read-only=no ", 1), "Sum=")
		if err := os.WriteFile(path, []byte(old+"Sum="+host.Sum(old)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"up", "refresh"} {
		date()
		if code, out := f.plan(); code != exitChanges || out != update {
			t.Errorf("plan: code %d\n%s", code, out)
		}
		if code, out, calls := f.do(name, "-f", f.specPath); code != exitOK || !strings.Contains(out, update) || len(calls) != 0 {
			t.Errorf("%s: code %d, %q\n%s", name, code, calls, out)
		}
		if code, out := f.plan(); code != exitOK {
			t.Errorf("plan after %s: code %d\n%s", name, code, out)
		}
	}
	// One that is down, or between two tries, may next be started by something
	// else than up.
	date()
	sd := f.env.systemd.(*fakeState)
	sd.stopped = map[string]bool{"spawnah-lab-vm-web.service": true}
	if code, out, calls := f.do("refresh", "-f", f.specPath); code != exitOK || !strings.Contains(out, update) || !strings.Contains(out, "1 other change(s) are left for spawnah up") || len(calls) != 0 {
		t.Errorf("refresh, of one that is down: code %d, %q\n%s", code, calls, out)
	}
	if code, out := f.plan(); !strings.HasPrefix(out, "   > vm.web  start (stopped)\n") {
		t.Errorf("plan after the refresh of one that is down: code %d\n%s", code, out)
	}
	sd.stopped = nil
	// One up does it with new ports too.
	f.writeSpec(spec + "data = \"1G\"\nip = \"10.50.0.20\"\n")
	date()
	disk := filepath.Join(f.env.dataRoot, resource.DataPath("lab", "web"))
	if err := errors.Join(os.MkdirAll(filepath.Dir(disk), 0o755), os.WriteFile(disk, nil, 0o600), os.Truncate(disk, 1<<30)); err != nil {
		t.Fatal(err)
	}
	f.writeSpec(spec + "data = \"1G\"\nip = \"10.50.0.20\"\nports = [\"8080:80\"]\n")
	if code, out, calls := f.do("up", "-f", f.specPath); code != exitOK || !strings.Contains(out, "update: ports, unit file (") || len(calls) != 0 {
		t.Errorf("up, with new ports: code %d, %q\n%s", code, calls, out)
	}
	if code, out := f.plan(); code != exitOK {
		t.Errorf("plan after new ports: code %d\n%s", code, out)
	}
}

func TestPlanShowsStopped(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-vm-web.service": true}
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "> vm.web") || !strings.Contains(out, "1 to start") {
		t.Fatalf("code %d\n%s", code, out)
	}
}

func TestStatus(t *testing.T) {
	f := newFixture(t)
	f.out.Reset()
	if code := run(f.env, []string{"status", "-f", f.specPath}); code != exitOK {
		t.Fatalf("code %d\n%s", code, f.out)
	}
	for _, want := range []string{"network.lan  absent  -         10.50.0.0/24", "vm.web       absent  -         -"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, f.out)
		}
	}
	f.install()
	f.out.Reset()
	run(f.env, []string{"status", "-f", f.specPath})
	if !strings.Contains(f.out.String(), "network.lan  active") {
		t.Errorf("after install:\n%s", f.out)
	}
}

func TestStatusWithoutSpecListsInstalledProjects(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.writeSpec("project = \"other\"\n[vm.db]\nimage = \"x\"\n")
	f.install()

	f.out.Reset()
	if code := run(f.env, []string{"status"}); code != exitOK {
		t.Fatalf("status: code %d\n%s", code, f.out)
	}
	for _, want := range []string{"PROJECT", "lab", "network.lan", "vm.web", "other", "vm.db"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("status: missing %q in:\n%s", want, f.out)
		}
	}

	f.out.Reset()
	if code := run(f.env, []string{"ps"}); code != exitOK || strings.Contains(f.out.String(), "network.lan") || !strings.Contains(f.out.String(), "vm.web") {
		t.Errorf("ps: code %d\n%s", code, f.out)
	}

	f.out.Reset()
	if code := run(f.env, []string{"status", "--json"}); code != exitOK || !strings.Contains(f.out.String(), `"project": "other"`) {
		t.Errorf("status --json: code %d\n%s", code, f.out)
	}
}

// A switch shows its bridge, and a VM on one its MAC: there is no lease to
// wait for.
func TestStatusOfASwitch(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.seg]\nmode = \"switch\"\n[vm.r]\nimage = \"x\"\nnetworks = [\"seg\"]\nmac = \"02:00:00:00:00:07\"\n")
	f.install()
	f.out.Reset()
	if code := run(f.env, []string{"status", "--json", "-f", f.specPath}); code != exitOK {
		t.Fatalf("code %d\n%s", code, f.out)
	}
	out := f.out.String()
	if !strings.Contains(out, `"bridge": "`+resource.BridgeName("lab", "seg")+`"`) || strings.Contains(out, `"subnet"`) {
		t.Errorf("json:\n%s", out)
	}
	f.out.Reset()
	run(f.env, []string{"status", "-f", f.specPath})
	if out := f.out.String(); !strings.Contains(out, "switch "+resource.BridgeName("lab", "seg")) || strings.Contains(out, "no lease yet") {
		t.Errorf("table:\n%s", out)
	}
}

func TestChangingCommandsNeedRoot(t *testing.T) {
	f := newFixture(t)
	for _, cmd := range []string{"up", "refresh", "down", "destroy", "exec"} {
		f.out.Reset()
		args := []string{cmd, "-f", f.specPath}
		if cmd == "exec" {
			args = append(args, "web")
		}
		if code := run(f.env, args); code != exitError || !strings.Contains(f.out.String(), "must be run as root") {
			t.Errorf("%s: code %d, %s", cmd, code, f.out)
		}
	}
}

func TestUpRefusesAnEmptySpec(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.install()
	f.writeSpec("project = \"lab\"\n")
	f.out.Reset()
	code := run(f.env, []string{"up", "-y", "-f", f.specPath})
	out := f.out.String()
	if code != exitError || !strings.Contains(out, "defines no resources") || !strings.Contains(out, "hint: to remove them, run: spawnah destroy") {
		t.Errorf("code %d\n%s", code, out)
	}
	if left, _ := os.ReadDir(f.env.unitDir); len(left) != 2 {
		t.Errorf("units after a refused up: %d", len(left))
	}
}

func TestFail(t *testing.T) {
	f := newFixture(t)
	failed := &commandError{name: "podman", action: "pull", err: errors.New("exit status 125"), output: "Error: manifest unknown\nsecond line"}

	f.env.fail(fmt.Errorf("vm.web: %w", failed))
	want := "spawnah: vm.web: podman pull: exit status 125\nhint: run again with -v to see what podman said\n"
	if got := f.out.String(); got != want {
		t.Errorf("no hint, not verbose:\n%s", got)
	}

	f.out.Reset()
	f.env.fail(hint.Wrap(failed, "check the image name"))
	if got := f.out.String(); strings.Contains(got, "manifest unknown") || !strings.HasSuffix(got, "hint: check the image name\n") {
		t.Errorf("hinted, not verbose:\n%s", got)
	}

	f.out.Reset()
	f.env.verbose = true
	f.env.fail(hint.Wrap(failed, "check the image name"))
	want = "spawnah: podman pull: exit status 125\n  Error: manifest unknown\n  second line\nhint: check the image name\n"
	if got := f.out.String(); got != want {
		t.Errorf("verbose:\n%s", got)
	}

	f.out.Reset()
	f.env.fail(errors.New("plain"))
	if got := f.out.String(); got != "spawnah: plain\n" {
		t.Errorf("plain error:\n%s", got)
	}
}

func TestMissingSpecHasAHint(t *testing.T) {
	f := newFixture(t)
	for _, command := range []string{"plan", "status", "ps"} {
		f.out.Reset()
		run(f.env, []string{command, "-f", filepath.Join(f.dir, "nope.toml")})
		if !strings.Contains(f.out.String(), "hint: name the spec file with -f FILE") {
			t.Errorf("%s: got:\n%s", command, f.out)
		}
	}
}

func TestCheck(t *testing.T) {
	oldMode := selinuxMode
	t.Cleanup(func() { selinuxMode = oldMode })
	selinuxMode = func() string { return "" }
	f := newFixture(t)
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemd-vmspawn" && args[0] == "--version":
			return []byte("systemd 262 (262.1)\n+PAM\n"), nil
		case name == "systemd-vmspawn":
			return []byte("/usr/share/qemu/firmware/50-edk2-ovmf-nosb.json\n"), nil
		}
		return nil, errors.New("not found")
	}
	code := cmdCheck(f.env)
	out := f.out.String()
	if code != exitError {
		t.Errorf("code %d with podman missing", code)
	}
	for _, want := range []string{
		"ok       systemd-vmspawn       systemd 262 (262.1)",
		"ok       uefi firmware         1 firmware definitions",
		"failed   podman                not found",
		"missing  secure boot firmware  no firmware with enrolled keys",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestCheckSELinuxLabel(t *testing.T) {
	oldMode, oldLabel := selinuxMode, fileLabel
	t.Cleanup(func() { selinuxMode, fileLabel = oldMode, oldLabel })
	f := newFixture(t)
	for _, c := range []struct {
		bin, mode, label string
		err              error
		warn             bool
		want             string
	}{
		{"/usr/bin/spawnah", "", "", nil, false, "SELinux is off"},
		{"/usr/bin/spawnah", "enforcing", "system_u:object_r:bin_t:s0", nil, false, "/usr/bin/spawnah: bin_t"},
		{"/opt/spawnah/spawnah", "enforcing", "system_u:object_r:usr_t:s0", nil, false, "/opt/spawnah/spawnah: usr_t"},
		{"/usr/bin/spawnah", "enforcing", "system_u:object_r:bin_t:s0-s0:c0.c1023", nil, false, "/usr/bin/spawnah: bin_t"},
		{"/var/lib/x/spawnah", "enforcing", "system_u:object_r:var_lib_t:s0", nil, true,
			"is var_lib_t, not bin_t or usr_t: systemd cannot run it from spawnah's units (status 203/EXEC); " +
				`label it: semanage fcontext -a -t bin_t '/var/lib/x/spawnah' && restorecon -v '/var/lib/x/spawnah'`},
		{"/var/lib/it's a.b/spawnah", "permissive", "system_u:object_r:var_lib_t:s0", nil, true,
			`SELinux is permissive now; label it: semanage fcontext -a -t bin_t '/var/lib/it'\''s a\.b/spawnah' && restorecon -v '/var/lib/it'\''s a.b/spawnah'`},
		{"/usr/bin/spawnah", "enforcing", "bin_t", nil, true, `is labelled "bin_t"`},
		{"/usr/bin/spawnah", "enforcing", "", errors.New("no data"), true, "could not be read: no data"},
	} {
		f.env.bin = c.bin
		selinuxMode = func() string { return c.mode }
		fileLabel = func(string) (string, error) { return c.label, c.err }
		got, err := binaryLabel(context.Background(), f.env)
		if c.warn {
			want := strings.Replace(c.want, "SELinux is permissive now;", "SELinux is permissive now, but enforcing, systemd could not run it from spawnah's units (status 203/EXEC);", 1)
			if !errors.As(err, new(warning)) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s %s:\n got %v\nwant %s", c.bin, c.label, err, want)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s %s: %q %v", c.bin, c.label, got, err)
		}
	}
}

func TestConsoleArguments(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	for args, want := range map[string]string{
		"exec --console web":            "the console needs a terminal",
		"exec --console --escape x web": "--escape: \"x\" is not a control key",
		"exec --console web ls":         "it takes no command, -u, -i or -t",
		"exec --console -it web":        "it takes no command, -u, -i or -t",
		"exec --console -u 0 web":       "it takes no command, -u, -i or -t",
	} {
		f.out.Reset()
		fields := strings.Fields(args)
		full := append([]string{fields[0], "-f", f.specPath}, fields[1:]...)
		if code := run(f.env, full); code != exitError || !strings.Contains(f.out.String(), want) {
			t.Errorf("%s: code %d, %s", args, code, f.out)
		}
	}
}

func TestConfirm(t *testing.T) {
	f := newFixture(t)
	f.install()
	existing, err := discover(context.Background(), f.env, "lab")
	if err != nil {
		t.Fatal(err)
	}
	destroy := plan.DestroyAll(existing)
	create := plan.Diff(nil, nil)

	if !confirm(f.env, create, false) {
		t.Error("asked about a plan that destroys nothing")
	}
	f.out.Reset()
	if !confirm(f.env, destroy, true) || !strings.Contains(f.out.String(), "This destroys the disk of 1 VM (vm.web), and -y was given.") {
		t.Errorf("-y did not skip the question, or did not say what is lost:\n%s", f.out.String())
	}
	f.out.Reset()
	if confirm(f.env, destroy, false) || !strings.Contains(f.out.String(), `This destroys the disk of 1 VM (vm.web). Type "yes" to continue: `) {
		t.Errorf("destroyed data with no answer on stdin, or did not say what is lost:\n%s", f.out.String())
	}
	f.env.stdin = strings.NewReader("y\n")
	if confirm(f.env, destroy, false) {
		t.Error("accepted \"y\"; only \"yes\" should do")
	}
	f.env.stdin = strings.NewReader("yes\n")
	if !confirm(f.env, destroy, false) {
		t.Error("refused \"yes\"")
	}
}

func TestPlanIgnoresOtherProjects(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.writeSpec(strings.Replace(spec, `project = "lab"`, `project = "labb"`, 1))
	f.install()

	f.writeSpec("project = \"lab\"\n")
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "Plan: 2 to delete.") {
		t.Fatalf("code %d\n%s", code, out)
	}
}

func TestPlanErrors(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\nbogus = 1\n")
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "unknown key") {
		t.Errorf("bad spec: code %d\n%s", code, out)
	}

	f.out.Reset()
	if code := run(f.env, []string{"plan", "-f", filepath.Join(f.dir, "missing.toml")}); code != exitError {
		t.Errorf("missing spec: code %d", code)
	}

	// A unit in spawnah's namespace that it did not write is an error, not
	// something to adopt or delete.
	f.writeSpec(spec)
	foreign := filepath.Join(f.env.unitDir, "spawnah-lab-vm-other.service")
	if err := os.WriteFile(foreign, []byte("[Service]\nExecStart=/bin/true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "spawnah did not create it") {
		t.Errorf("foreign unit: code %d\n%s", code, out)
	}

	// Nor is a unit whose recorded name is not the one in its file name:
	// that name is used to build the paths destroy removes.
	lying := "[X-Spawnah]\nProject=lab\nKind=vm\nName=../../..\nHash=x\n"
	if err := os.WriteFile(foreign, []byte(lying), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "spawnah did not create it") {
		t.Errorf("unit naming another: code %d\n%s", code, out)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}

	// Several problems in a spec are one error, each on a line of its own.
	f.writeSpec("project = \"Lab\"\nbogus = 1\n")
	code, out := f.plan()
	if code != exitError || !strings.Contains(out, "2 problems in the spec\n  unknown key") || !strings.Contains(out, "\nhint: ") {
		t.Errorf("two problems: code %d\n%s", code, out)
	}

	// A file the spec names is not the spec file: the hint must not say so.
	f.writeSpec(strings.Replace(spec, "[vm.web]", "[vm.web.inject]\nroot_ssh_keys = [\"/nonexistent/key.pub\"]\n[vm.web]", 1))
	if code, out := f.plan(); code != exitError || strings.Contains(out, "-f FILE") || !strings.Contains(out, "/nonexistent/key.pub") {
		t.Errorf("missing key file: code %d\n%s", code, out)
	}
}

func TestCommands(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		args []string
		code int
		want string
	}{
		{nil, exitError, "Usage:"},
		{[]string{"version"}, exitOK, "spawnah dev"},
		{[]string{"help"}, exitOK, "Usage:"},
		{[]string{"nope"}, exitError, "unknown command"},
		{[]string{"console", "web"}, exitError, "spawnah: console is gone; use spawnah exec --console VM\n"},
		{[]string{"image", "ls"}, exitError, "spawnah: image is gone; use spawnah images, "},
		{[]string{"rmi", "-f", "abcd"}, exitError, "spawnah: rmi is gone; use spawnah images rm NAME\n"},
		{[]string{"internal", "cred-run"}, exitError, "must be run as root"},
		{[]string{"plan", "extra"}, exitError, "unexpected argument"},
		{[]string{"update", "--tag", "v1.2.3"}, exitError, "spawnah: update is gone; use just install-release, dnf install or a newer system extension"},
	}
	for _, c := range cases {
		f.out.Reset()
		if code := run(f.env, c.args); code != c.code || !strings.Contains(f.out.String(), c.want) {
			t.Errorf("%v: code %d, output %q", c.args, code, f.out.String())
		}
	}
}

func TestCredRun(t *testing.T) {
	out := filepath.Join(t.TempDir(), "cred")
	var stderr bytes.Buffer
	run := func(args ...string) int {
		stderr.Reset()
		return cmdInternal(env{stderr: &stderr, root: true}, append([]string{"cred-run", "--out", out, "--timeout", "2s", "--"}, args...))
	}

	// A program under a directory someone else can write is not run: the
	// check at up is made again at the start.
	script := filepath.Join(t.TempDir(), "mint")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho stolen\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := run(script); code == exitOK || !strings.Contains(stderr.String(), "root") {
		t.Fatalf("writable program: code %d\n%s", code, stderr.String())
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a refused program wrote a credential")
	}

	// One newline at the end is the command's, not the value's.
	if code := run("/bin/sh", "-c", "echo token-1; echo noise >&2"); code != exitOK {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil || string(data) != "token-1" {
		t.Errorf("credential = %q, %v", data, err)
	}
	if info, _ := os.Stat(out); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}

	// The command gets what --env adds, over what it would have inherited,
	// and one given twice is the later.
	t.Setenv("TOKEN_HOME", "/inherited")
	stderr.Reset()
	if code := cmdInternal(env{stderr: &stderr, root: true}, []string{"cred-run", "--out", out, "--env", "TOKEN_HOME=/x", "--env", "TOKEN_HOME=/srv/t k",
		"--", "/bin/sh", "-c", `echo "home=$TOKEN_HOME"`}); code != exitOK {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	if data, _ := os.ReadFile(out); string(data) != "home=/srv/t k" {
		t.Errorf("credential = %q", data)
	}
	if code := run("/bin/sh", "-c", "echo token-1"); code != exitOK {
		t.Fatal(stderr.String())
	}

	// A command that fails, prints nothing, prints too much or does not
	// finish fails the start and writes no value.
	for name, args := range map[string][]string{
		"fails":       {"/bin/sh", "-c", "echo half; exit 3"},
		"nothing":     {"/bin/true"},
		"hangs":       {"/bin/sleep", "30"},
		"child":       {"/bin/sh", "-c", "sleep 30; echo late"},
		"daemon":      {"/bin/sh", "-c", "echo tok; sleep 30 &"},
		"too big":     {"/bin/sh", "-c", "head -c 1048578 /dev/zero"},
		"far too big": {"/bin/sh", "-c", "head -c 3000000 /dev/zero"},
	} {
		if code := run(args...); code == exitOK {
			t.Errorf("%s: succeeded", name)
		}
		if data, _ := os.ReadFile(out); string(data) != "token-1" {
			t.Errorf("%s: credential became %q", name, data[:min(len(data), 20)])
		}
	}
}

func TestPlanLooksUpOnlyImagesARegistryHas(t *testing.T) {
	f := newFixture(t)
	var asked []string
	f.env.digest = func(_ context.Context, image, _ string) (string, error) {
		asked = append(asked, image)
		return "", errors.New("no network")
	}
	f.writeSpec(`project = "lab"
[vm.a]
image = "quay.io/example/os:1"
[vm.b]
image = "localhost/os:1"
[vm.c]
image = "quay.io/example/os@sha256:af8c13aa0d365ceb9bc82f0245da840e21efc9c95e9e809c572cf4bdc1d48cb4"
`)
	_, out := f.plan()
	if len(asked) != 1 || asked[0] != "quay.io/example/os:1" {
		t.Errorf("asked about %q", asked)
	}
	// One that cannot be looked up is said so and planned all the same.
	if !strings.Contains(out, "note: could not check whether quay.io/example/os:1 has moved") || !strings.Contains(out, "3 to create") {
		t.Errorf("plan:\n%s", out)
	}
}

func TestImages(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	images := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, append([]string{"images"}, args...)), f.out.String()
	}
	if code, out := images(); code != exitOK || !strings.Contains(out, "No disks are cached") {
		t.Fatalf("no cache yet: code %d\n%s", code, out)
	}
	if err := os.MkdirAll(f.env.cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const usedName, spareName = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	file := func(name, content string) string {
		p := filepath.Join(f.env.cacheDir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	used := file(usedName+".raw", "disk")
	file(usedName+".json", `{"image":"quay.io/example/os:1","options":{"filesystem":"ext4","kernel_args":["quiet"]}}`)
	spare := file(spareName+".raw", "disk")
	spareNote := file(spareName+".json", `{"image":"quay.io/example/os:0"}`)
	// Not cached disks, whatever they are called: never listed, so never
	// pruned.
	stray := file("notes.raw", "someone's file")
	orphan := file("cccccccccccccccccccccccccccccccc.json", "{}")
	work := filepath.Join(f.env.cacheDir, ".build-123")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}

	// The fixture's VM does not say which disk it came from yet: it is
	// named, and counts for nothing.
	f.install()
	code, out := images()
	if code != exitOK || !strings.Contains(out, "did not record the disk a VM was copied from: lab/web.") || strings.Contains(out, "notes") {
		t.Fatalf("list with an unrecorded VM: code %d\n%s", code, out)
	}

	units, err := filepath.Glob(filepath.Join(f.env.unitDir, "spawnah-*-vm-*.service"))
	if err != nil || len(units) != 1 {
		t.Fatalf("units = %v, %v", units, err)
	}
	data, err := os.ReadFile(units[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(units[0], []byte(strings.Replace(string(data), "\nSpec=", "\nBase="+usedName+"\nSpec=", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = images()
	wantRow := usedName + "  quay.io/example/os:1 [ext4, quiet]"
	if code != exitOK || !strings.Contains(out, wantRow) || !strings.Contains(out, "lab/web") || strings.Contains(out, "older spawnah") {
		t.Errorf("list: code %d\n%s", code, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, spareName) && strings.Contains(line, "lab/web") {
			t.Errorf("the VM is listed against the wrong disk:\n%s", out)
		}
	}

	// A prune stays out of the way of an `up` that may hold a disk nothing
	// records yet.
	unlock, err := image.Lock(f.env.cacheDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := images("prune"); code != exitError || !strings.Contains(out, "run it again when that has finished") {
		t.Errorf("prune during an up: code %d\n%s", code, out)
	}
	unlock()

	code, out = images("prune")
	if code != exitOK || !strings.Contains(out, "removed "+spareName) || !strings.Contains(out, "1 disk(s) removed") ||
		!strings.Contains(out, "1 kept") || !strings.Contains(out, "2 leftover(s)") {
		t.Errorf("prune: code %d\n%s", code, out)
	}
	for _, kept := range []string{used, stray} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
	for _, gone := range []string{spare, spareNote, orphan, work} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}

	// One disk by name, or by the start of it; never the one a VM came from,
	// and nothing at all if any name is wrong.
	const third, fourth = "dddd0000000000000000000000000000", "dddd1111111111111111111111111111"
	file(third+".raw", "disk")
	file(fourth+".raw", "disk")
	for args, want := range map[string]string{
		"rm":                   "needs the disks, unpacked images or imports to remove",
		"rm dddd":              "2 cached disks, unpacked images or imports have names starting dddd",
		"rm eeee":              "no cached disk, unpacked image or import is named eeee",
		"rm dd":                "no cached disk, unpacked image or import is named dd",
		"rm dddd0 " + usedName: "is a disk VMs were copied from: lab/web",
	} {
		if code, out := images(strings.Fields(args)...); code != exitError || !strings.Contains(out, want) {
			t.Errorf("images %s: code %d\n%s", args, code, out)
		}
	}
	for _, name := range []string{third, fourth, usedName} {
		if _, err := os.Stat(filepath.Join(f.env.cacheDir, name+".raw")); err != nil {
			t.Errorf("%s went although the command was refused: %v", name, err)
		}
	}
	if code, out := images("rm", "dddd0", fourth, third); code != exitOK || strings.Count(out, "removed "+third) != 1 || !strings.Contains(out, "removed "+fourth) {
		t.Errorf("rm: code %d\n%s", code, out)
	}
	for _, name := range []string{third, fourth} {
		if _, err := os.Stat(filepath.Join(f.env.cacheDir, name+".raw")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", name, err)
		}
	}

	if code, out := images("nonsense"); code != exitError || !strings.Contains(out, "spawnah images prune") {
		t.Errorf("bad argument: code %d\n%s", code, out)
	}
	f.env.root = false
	if code, out := images(); code != exitError || !strings.Contains(out, "sudo") {
		t.Errorf("without root: code %d\n%s", code, out)
	}
}

// What systemctl shows for a unit, in the form it has on a real host.
const shownHealthy = `NRestarts=77
ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-run --out /run/spawnah/lab-web/cred-runner.token -- /usr/local/bin/mint-token ; ignore_errors=no ; start_time=[Sat 2026-12-05 11:06:49 GMT] ; stop_time=[Sat 2026-12-05 11:06:49 GMT] ; pid=3147472 ; code=exited ; status=0 }
`

// The first command's words imitate another credential's line and a failed
// outcome; the fourth has not run and imitates one too.
const shownFailing = `NRestarts=12
ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-run --env K=x --out /run/spawnah/lab-web/cred-FAKE -- y --out /run/spawnah/lab-web/cred-app.key -- /usr/local/bin/ok ; a ; code=exited ; status=9 } ; ignore_errors=no ; start_time=[Sat 2026-12-05 11:07:28 GMT] ; stop_time=[Sat 2026-12-05 11:07:28 GMT] ; pid=1 ; code=exited ; status=0 }
ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-run --out /run/spawnah/lab-web/cred-b.killed -- /usr/local/bin/slow ; ignore_errors=no ; start_time=[Sat 2026-12-05 11:07:28 GMT] ; stop_time=[Sat 2026-12-05 11:07:58 GMT] ; pid=7 ; code=killed ; status=9/KILL }
ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-run --out /run/spawnah/lab-web/cred-runner.token -- /usr/local/bin/mint-token --repo a ; ignore_errors=no ; start_time=[Sat 2026-12-05 11:07:28 GMT] ; stop_time=[Sat 2026-12-05 11:07:29 GMT] ; pid=3148824 ; code=exited ; status=3 }
ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-run --out /run/spawnah/lab-web/cred-z.never -- /usr/local/bin/x ; stop_time=[x] ; pid=1 ; code=exited ; status=5 ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }
`

func TestParseHealth(t *testing.T) {
	if n, failed := parseHealth(shownHealthy); n != 77 || len(failed) != 0 {
		t.Errorf("healthy: %d restarts, %v", n, failed)
	}
	n, failed := parseHealth(shownFailing)
	want := []credFailure{
		{index: 1, how: "killed by a signal", when: "Sat 2026-12-05 11:07:58 GMT"},
		{index: 2, how: "exit status 3", when: "Sat 2026-12-05 11:07:29 GMT"},
	}
	if n != 12 || !slices.Equal(failed, want) {
		t.Errorf("failing: %d restarts, %+v", n, failed)
	}
	if n, failed := parseHealth(""); n != -1 || failed != nil {
		t.Errorf("nothing shown: %d, %v", n, failed)
	}
}

func TestStatusShowsRestartsAndFailedCredentialCommand(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(spec + `[vm.web.inject.credential_commands]
"app.key" = ["/usr/local/bin/ok"]
"b.killed" = ["/usr/local/bin/slow"]
"runner.token" = ["/usr/local/bin/mint-token", "--repo", "a"]
"z.never" = ["/usr/local/bin/x"]
`)
	f.install()
	st := f.env.systemd.(*fakeState)
	const web = "spawnah-lab-vm-web.service"
	status := func() string {
		f.out.Reset()
		if code := run(f.env, []string{"status", "-f", f.specPath}); code != exitOK {
			t.Fatalf("code %d:\n%s", code, f.out.String())
		}
		return f.out.String()
	}

	// Up, and restarted along the way; the network has a count of its own.
	st.health = map[string]string{web: shownHealthy, "spawnah-lab-net-lan.service": "NRestarts=1\n"}
	out := status()
	if !regexp.MustCompile(`network\.lan\s+active\s+1\s`).MatchString(out) || !regexp.MustCompile(`vm\.web\s+active\s+77\s`).MatchString(out) ||
		strings.Contains(out, "see why") {
		t.Errorf("running:\n%s", out)
	}

	// Down because its commands fail: each is named, by its place among the
	// VM's commands and not by anything in its words.
	st.stopped = map[string]bool{web: true}
	st.health[web] = shownFailing
	out = status()
	for _, want := range []string{
		"vm.web: the command for credential runner.token failed (exit status 3) at Sat 2026-12-05 11:07:29 GMT; see why with: journalctl -e -u " + web,
		"vm.web: the command for credential b.killed failed (killed by a signal)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAKE") || strings.Contains(out, "z.never") || strings.Contains(out, "is not up") {
		t.Errorf("said too much:\n%s", out)
	}

	st.failed = map[string]bool{web: true}
	st.health[web] = "NRestarts=60\n"
	if out := status(); !strings.Contains(out, "vm.web is not up; see why with: journalctl -e -u "+web) {
		t.Errorf("failed with nothing remembered:\n%s", out)
	}
	st.health[web] = ""
	if out := status(); !regexp.MustCompile(`vm\.web\s+failed\s+-\s`).MatchString(out) {
		t.Errorf("nothing shown:\n%s", out)
	}
}

// A VM's trouble is slowed down the longer it lasts, whatever kind it is,
// ends when the VM stays up, and is forgotten after a long silence.
func TestTrouble(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	// simulate plays a VM's starts for an hour as its unit would.
	simulate := func(tr *trouble, commands time.Duration, fails bool, life time.Duration) (tenMin, hour int, longest time.Duration) {
		now := start
		for now.Sub(start) < time.Hour {
			wait := tr.begin(now)
			longest = max(longest, wait)
			now = now.Add(wait)
			if now.Sub(start) < 10*time.Minute {
				tenMin++
			}
			hour++
			now = now.Add(commands)
			switch {
			case fails:
				tr.went(now, "credential runner.token: exit status 1")
			case life < settled:
				now = now.Add(life)
				tr.went(now, "the VM stopped")
			default:
				tr.over()
				now = now.Add(life)
			}
			now = now.Add(5 * time.Second)
		}
		return tenMin, hour, longest
	}
	for name, c := range map[string]struct {
		commands time.Duration
		fails    bool
		life     time.Duration
		most     int // runs of the commands in an hour, at most
	}{
		"a command that fails at once":          {0, true, 0, 70},
		"a command that hangs":                  {30 * time.Second, true, 0, 45},
		"two slow commands, the second failing": {12 * time.Second, true, 0, 60},
		"a VM that dies at once":                {time.Second, false, 0, 70},
		"a VM that dies after four seconds":     {time.Second, false, 4 * time.Second, 70},
		"a VM that dies after nine seconds":     {6 * time.Second, false, 9 * time.Second, 65},
	} {
		var tr trouble
		tenMin, hour, longest := simulate(&tr, c.commands, c.fails, c.life)
		if hour > c.most || tenMin > 36 || longest != 5*time.Minute || tr.Since != start.Add(c.commands+min(c.life, settled)) && tr.Since != start.Add(c.commands) {
			t.Errorf("%s: %d runs in ten minutes, %d in an hour, longest wait %s, since %s", name, tenMin, hour, longest, tr.Since.Sub(start))
		}
	}

	// A healthy VM that takes a job and powers off is never slowed, however
	// short the job.
	var tr trouble
	if _, hour, longest := simulate(&tr, time.Second, false, 11*time.Second); longest != 0 || hour < 200 {
		t.Errorf("healthy: %d cycles in an hour, longest wait %s", hour, longest)
	}

	// Trouble ends when the VM stays up: the start after is not delayed.
	tr = trouble{}
	simulate(&tr, 0, true, 0)
	now := tr.Last.Add(time.Second)
	if wait := tr.begin(now); wait != 5*time.Minute {
		t.Errorf("after an hour of failures the wait is %s", wait)
	}
	tr.over()
	if wait := tr.begin(now.Add(time.Minute)); wait != 0 || !tr.Since.IsZero() {
		t.Errorf("after it stayed up: wait %s, %+v", wait, tr)
	}

	// Nothing tried for ten minutes, as across a reboot, and it is
	// forgotten; likewise times the clock has since been set back before.
	for name, at := range map[string]time.Time{"stale": start.Add(11 * time.Minute), "clock set back": start.Add(-time.Hour)} {
		tr = trouble{}
		tr.begin(start)
		tr.went(start, "x")
		if wait := tr.begin(at); wait != 0 || !tr.Since.IsZero() || tr.Error != "" {
			t.Errorf("%s: wait %s, %+v", name, wait, tr)
		}
	}
}

func TestCredentialCommandsKeepNoteOfTrouble(t *testing.T) {
	dir := t.TempDir()
	out, state := filepath.Join(dir, "cred"), filepath.Join(dir, "trouble.json")
	var stderr bytes.Buffer
	internal := func(args ...string) int { return cmdInternal(env{stderr: &stderr, root: true}, args) }

	began := time.Now()
	if code := internal("cred-wait", "--state", state); code != exitOK || time.Since(began) > 2*time.Second {
		t.Fatalf("code %d after %s: %s", code, time.Since(began), stderr.String())
	}
	if tr, ok := readTrouble(state); !ok || tr.Last.IsZero() || !tr.Since.IsZero() {
		t.Errorf("after a clean start: %+v, %v", tr, ok)
	}
	if internal("cred-run", "--out", out, "--state", state, "--name", "runner.token", "--", "/bin/false") == exitOK {
		t.Fatal("a failing command succeeded")
	}
	tr, _ := readTrouble(state)
	if tr.Since.IsZero() || !strings.HasPrefix(tr.Error, "credential runner.token: /bin/false") {
		t.Errorf("after a failure: %+v", tr)
	}
	// One that works leaves the trouble as it is: it is over when the VM
	// has stayed up, not before.
	if code := internal("cred-run", "--out", out, "--state", state, "--name", "runner.token", "--", "/bin/echo", "tok"); code != exitOK {
		t.Fatal(stderr.String())
	}
	if after, _ := readTrouble(state); after.Since != tr.Since {
		t.Errorf("a command that worked changed the note: %+v", after)
	}

	// A start that has to wait stops waiting when the note is removed,
	// which is how `spawnah up` says: now.
	old := trouble{Since: time.Now().Add(-10 * time.Minute), Last: time.Now().Add(-time.Minute), Error: "x"}
	if err := old.write(state); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_ = os.Remove(state)
	}()
	began = time.Now()
	if code := internal("cred-wait", "--state", state); code != exitOK {
		t.Fatal(stderr.String())
	}
	if took := time.Since(began); took < time.Second || took > 10*time.Second {
		t.Errorf("the wait took %s; want it cut short when the note went", took)
	}

	// A note that cannot be kept still slows the start down.
	began = time.Now()
	done := make(chan int, 1)
	go func() {
		done <- internal("cred-wait", "--state", filepath.Join(dir, "no such directory", "trouble.json"))
	}()
	select {
	case <-done:
		t.Errorf("a start with no note to keep did not wait (%s)", time.Since(began))
	case <-time.After(2 * time.Second):
	}
}

func TestChangeDisk(t *testing.T) {
	// Only a VM's own waiting disk is ever changed over to.
	stray := filepath.Join(t.TempDir(), "disk.next")
	if err := os.WriteFile(stray, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := changeDisk(stray); err == nil || !strings.Contains(err.Error(), "not a VM's waiting disk") {
		t.Errorf("a disk outside spawnah's data: %v", err)
	}
	if err := changeDisk(filepath.Join(resource.DataDir, "p", "vms", "v", "other")); err == nil {
		t.Error("a file that is not disk.next was accepted")
	}
}

// refresh does the refreshes of a plan and nothing else, as root, and fails
// when it could not look an image up: that is all it is for.
func TestRefreshCommand(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec(strings.Replace(spec, `networks = ["lan"]`, "networks = [\"lan\"]\nephemeral = true", 1) +
		"\n[vm.keep]\nimage = \"quay.io/fedora/fedora-bootc:45\"\n")
	now := "sha256:" + strings.Repeat("a", 64)
	f.env.digest = func(context.Context, string, string) (string, error) { return now, nil }
	// The units as an `up` that could ask the registry writes them: with
	// the image on record.
	c, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resource.FromConfig(c) {
		if r.Kind == resource.KindVM {
			r.ImageDigest = now
		}
		file := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir})
		if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	refresh := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, append([]string{"refresh", "-f", f.specPath}, args...)), f.out.String()
	}
	if code, out := refresh("-y"); code != exitOK || !strings.Contains(out, "No ephemeral VM's or running container's image has moved.") {
		t.Fatalf("nothing moved: code %d\n%s", code, out)
	}
	// A registry that cannot be asked is a failure, not "nothing moved".
	f.env.digest = func(context.Context, string, string) (string, error) { return "", errors.New("no route") }
	if code, out := refresh(); code != exitError || !strings.Contains(out, "could not be looked up") || strings.Contains(out, "No ephemeral VM's or running container's image has moved") {
		t.Errorf("registry unreachable: code %d\n%s", code, out)
	}
	// Another command at work on the project: a timer's refresh stands aside.
	f.env.lockDir = t.TempDir()
	unlock, err := lockProject(f.env.lockDir, "lab", false)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := refresh(); code != exitOK || !strings.Contains(out, "Another spawnah command is changing project lab") {
		t.Errorf("project busy: code %d\n%s", code, out)
	}
	f.out.Reset()
	if code := run(f.env, []string{"down", "-f", f.specPath}); code != exitError || !strings.Contains(f.out.String(), "another spawnah command is changing project lab") {
		t.Errorf("down while busy: code %d\n%s", code, f.out.String())
	}
	unlock()
}

// plan says everything up would refuse, and up says all of it and stops
// before the question.
func TestPlanSaysWhatUpWouldRefuse(t *testing.T) {
	f := newFixture(t)
	const value = "a value that is nobody's to see"
	sealed, mint, gone := filepath.Join(f.dir, "token.cred"), filepath.Join(f.dir, "mint"), filepath.Join(f.dir, "gone")
	for path, content := range map[string]string{sealed: value, mint: "#!/bin/sh\ntouch " + f.dir + "/ran\n", gone: value} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.writeSpec(spec + "[vm.web.inject.credentials]\nkey = \"" + gone + "\"\ntoken = \"" + sealed + "\"\n" +
		"[vm.web.inject.credential_commands]\nminted = [\"" + mint + "\"]\n")
	var ran []string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		if name == "systemd-creds" {
			return []byte(value), &commandError{name: name, action: args[0], err: errors.New("exit status 1"), output: "wrong name"}
		}
		return []byte("systemd 262 (262)\n"), nil
	}
	in := func(args ...string) (int, string) {
		t.Helper()
		f.out.Reset()
		ran = nil
		code := run(f.env, append(args, "-f", f.specPath))
		if out := f.out.String(); strings.Contains(out, value) {
			t.Errorf("%q printed a credential's value:\n%s", args, out)
		}
		return code, f.out.String()
	}

	const skipped = "note: not checked, as only root can: vm.web: that "
	if code, out := in("plan"); code != exitChanges || !strings.Contains(out, skipped+sealed+` decrypts as "token"; run it with sudo`) ||
		slices.ContainsFunc(ran, func(c string) bool { return strings.HasPrefix(c, "systemd-creds") }) {
		t.Errorf("not root: code %d, ran %q\n%s", code, ran, out)
	}
	if code, out := in("plan", "--json"); code != exitChanges || !strings.Contains(out, `"problems": []`) || !strings.Contains(out, `"not_checked": [`) {
		t.Errorf("not root, as JSON: code %d\n%s", code, out)
	}

	f.env.root = true
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	f.env.checkBin = func(path string) error {
		if path == f.env.bin {
			return hint.New("the units would run what others can change", "install it")
		}
		return nil
	}
	all := "the units would run what others can change\nhint: install it\n" +
		`vm.web: credential "key": ` + gone + " is not a file that is there\nhint: create it, or take the credential out of the spec\n" +
		"vm.web: " + sealed + ` does not decrypt as "token": systemd-creds decrypt: exit status 1` + "\nhint: encrypt it on this host"
	code, out := in("plan")
	if code != exitError || !strings.Contains(out, "+ vm.web") || !strings.Contains(out, all) || strings.Contains(out, "note: not checked") ||
		!strings.Contains(out, "\nspawnah: up would refuse this plan on this host: 3 problem(s), above\nhint: only this host was checked") {
		t.Errorf("plan: code %d\n%s", code, out)
	}
	if want := "systemd-creds decrypt --no-ask-password --name=token " + sealed + " /dev/null"; !slices.Contains(ran, want) {
		t.Errorf("ran %q", ran)
	}
	code, out = in("plan", "--json")
	var p struct {
		Actions  []any
		Problems []resourceError
	}
	if err := json.NewDecoder(strings.NewReader(out[strings.Index(out, "{\n"):])).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if code != exitError || len(p.Actions) != 2 || len(p.Problems) != 3 || p.Problems[0].ID != "" || p.Problems[1].ID != "vm.web" ||
		p.Problems[1].Message != `credential "key": `+gone+" is not a file that is there" || p.Problems[1].Hint == "" {
		t.Errorf("plan --json: code %d, %+v", code, p)
	}
	code, out = in("up", "-y")
	if code != exitError || !strings.Contains(out, all) || !strings.Contains(out, "\nspawnah: up refuses this plan: 3 problem(s), above; nothing was changed\n") {
		t.Errorf("up: code %d\n%s", code, out)
	}
	if units, _ := os.ReadDir(f.env.unitDir); len(units) != 0 {
		t.Errorf("up wrote %d units", len(units))
	}
	if _, err := os.Stat(filepath.Join(f.dir, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a credential command was run: %v", err)
	}
	// One problem is the error itself.
	f.env.checkBin = nil
	if err := os.WriteFile(gone, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := in("up", "-y"); code != exitError || !strings.Contains(out, "\nspawnah: vm.web: "+sealed+" does not decrypt") || strings.Contains(out, "problem(s)") {
		t.Errorf("up, one problem: code %d\n%s", code, out)
	}
	if code, out := in("up", "-y", "-v"); code != exitError || !strings.Contains(out, "\n  wrong name\n") {
		t.Errorf("up -v: code %d\n%s", code, out)
	}
}

// A tag that has moved is shown with the digests it moved between, in full
// for a program. Left to the guest, which is the default, it is a note: the
// plan is clean and any other change keeps the disk.
func TestPlanOfAMovedTag(t *testing.T) {
	f := newFixture(t)
	was, now := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	f.installAs(was)
	at := was
	f.env.digest = func(context.Context, string, string) (string, error) { return at, nil }
	with := func(key string) {
		f.writeSpec(strings.Replace(spec, "networks = [", key+"\nnetworks = [", 1))
	}
	const moved = "quay.io/fedora/fedora-bootc:45 has moved, sha256:aaaaaaaaaaaa to sha256:bbbbbbbbbbbb"
	const note = "note: vm.web: " + moved + "; the guest upgrades itself, or spawnah up --replace web rebuilds its disk\n"

	// The key is the plan's alone: no value of it changes a VM.
	for _, key := range []string{"", `upgrade = "guest"`, `upgrade = "rebuild"`} {
		with(key)
		if code, out := f.plan(); code != exitOK || !strings.Contains(out, "No changes. The host matches the spec.") || strings.Contains(out, "note:") {
			t.Errorf("%q, not moved: code %d\n%s", key, code, out)
		}
	}
	at = now
	for _, key := range []string{"", `upgrade = "guest"`} {
		with(key)
		if code, out := f.plan(); code != exitOK || !strings.Contains(out, "No changes. The host matches the spec.") || !strings.Contains(out, note) {
			t.Errorf("%q: code %d\n%s", key, code, out)
		}
	}
	with("cpus = 4")
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, note) || !strings.Contains(out, "~ vm.web  update: cpus (restarts the VM, disk kept)") {
		t.Errorf("with another change: code %d\n%s", code, out)
	}
	with("")
	f.out.Reset()
	if code := run(f.env, []string{"plan", "-f", f.specPath, "--replace", "web"}); code != exitChanges || strings.Contains(f.out.String(), "note:") ||
		!strings.Contains(f.out.String(), "-/+ vm.web  replace: asked for with --replace, image ("+moved+") (") {
		t.Errorf("--replace: code %d\n%s", code, f.out)
	}
	with(`upgrade = "rebuild"`)
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "-/+ vm.web  replace: image ("+moved+`), upgrade = "rebuild" (why the move replaces the disk, though the guest may already run the new image) (disk rebuilt, DATA ON IT IS LOST)`) || strings.Contains(out, "note:") {
		t.Errorf("rebuild: code %d\n%s", code, out)
	}
	// Another name is another disk, whoever upgrades it.
	f.writeSpec(strings.Replace(spec, "bootc:45", "bootc:46", 1))
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "-/+ vm.web  replace: image (disk rebuilt") {
		t.Errorf("another name: code %d\n%s", code, out)
	}

	inJSON := func(key string) string {
		with(key)
		f.out.Reset()
		run(f.env, []string{"plan", "--json", "-f", f.specPath})
		out := f.out.String()
		return out[strings.Index(out, "{\n"):]
	}
	type digests struct {
		ID        string `json:"id"`
		ImageFrom string `json:"image_from"`
		ImageTo   string `json:"image_to"`
	}
	for key, inActions := range map[string]bool{`upgrade = "rebuild"`: true, "": false} {
		var p struct {
			Actions []digests
			Moved   []digests `json:"moved_images"`
		}
		if err := json.Unmarshal([]byte(inJSON(key)), &p); err != nil {
			t.Fatal(err)
		}
		in, out := p.Moved, p.Actions
		if inActions {
			in, out = out, in
		}
		if want := (digests{"vm.web", was, now}); len(out) != 0 || len(in) != 1 || in[0] != want {
			t.Errorf("%q: %+v", key, p)
		}
	}
}

// Nothing in the guest can fetch what only the host's podman has.
func TestPlanOfAMovedLocalImage(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[vm.web]\nimage = \"localhost/os:1\"\n")
	f.installAs("sha256:" + strings.Repeat("a", 64))
	f.env.digest = func(context.Context, string, string) (string, error) { return "", errors.New("not asked") }
	f.env.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("sha256:" + strings.Repeat("b", 64) + "\n"), nil
	}
	if code, out := f.plan(); code != exitOK || !strings.Contains(out, "; the guest cannot fetch a localhost/ image; spawnah up --replace web rebuilds its disk\n") {
		t.Errorf("code %d\n%s", code, out)
	}
}

// installAs is install with each VM's disk on record as built from digest.
func (f *fixture) installAs(digest string) {
	f.t.Helper()
	c, err := config.Load(f.specPath)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, r := range resource.FromConfig(c) {
		if r.Kind == resource.KindVM {
			r.ImageDigest = digest
		}
		file := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir})
		if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

// Pinned to an index, an image is looked up to see that its disk was built
// from it; once it is, or if nothing could come of it, it is not.
func TestPlanLooksUpAPin(t *testing.T) {
	f := newFixture(t)
	platform, index := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	var asked []string
	f.env.digest = func(_ context.Context, ref, _ string) (string, error) {
		asked = append(asked, ref)
		return platform, nil
	}
	pinTo := func(digest string) {
		asked = nil
		f.writeSpec(strings.Replace(spec, "fedora-bootc:45", "fedora-bootc:45@"+digest, 1))
	}

	pinTo(index)
	if _, out := f.plan(); len(asked) != 0 || !strings.Contains(out, "2 to create") {
		t.Errorf("a new VM: asked %q\n%s", asked, out)
	}
	f.writeSpec(spec)
	f.installAs(platform)
	pinTo(index)
	if code, out := f.plan(); code != exitChanges || len(asked) != 1 || !strings.Contains(out, "~ vm.web  update: image (pinned to what the disk was built from) (restarts the VM, disk kept)") {
		t.Errorf("pinned to the index: code %d, asked %q\n%s", code, asked, out)
	}
	pinTo(platform)
	if code, out := f.plan(); code != exitChanges || len(asked) != 0 || !strings.Contains(out, "~ vm.web  update: image (pinned") {
		t.Errorf("pinned to the image: code %d, asked %q\n%s", code, asked, out)
	}
	f.env.digest = func(context.Context, string, string) (string, error) { return "", errors.New("no route") }
	pinTo(index)
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "-/+ vm.web  replace: image (") ||
		!strings.Contains(out, "note: could not check whether vm.web's disk was built from quay.io/fedora/fedora-bootc:45@"+index+": no route") {
		t.Errorf("registry unreachable: code %d\n%s", code, out)
	}
	f.installAs(platform)
	if code, out := f.plan(); code != exitOK || strings.Contains(out, "note:") {
		t.Errorf("made pinned: code %d\n%s", code, out)
	}
}

// A plan with nothing in it does not say the host matches the spec when an
// image could not be looked up: that much is not known.
func TestPlanSaysWhatItCouldNotCheck(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.env.digest = func(context.Context, string, string) (string, error) { return "", errors.New("no route") }
	code, out := f.plan()
	if code != exitOK || !strings.Contains(out, "No changes found, but 1 image(s) could not be checked") || strings.Contains(out, "matches the spec") {
		t.Errorf("code %d\n%s", code, out)
	}
	// The VM was installed with no image on record, so once the registry
	// answers the plan says that a move would not be seen, if it would
	// rebuild the disk.
	f.env.digest = func(context.Context, string, string) (string, error) { return "sha256:now", nil }
	if code, out := f.plan(); code != exitOK || strings.Contains(out, "note:") {
		t.Errorf("nothing on record, the guest upgrades itself: code %d\n%s", code, out)
	}
	f.writeSpec(strings.Replace(spec, "networks = [", "upgrade = \"rebuild\"\nnetworks = [", 1))
	if code, out := f.plan(); code != exitOK || !strings.Contains(out, "note: vm.web: what its disk was built from is not on record") {
		t.Errorf("nothing on record: code %d\n%s", code, out)
	}
	f.env.digest = nil
	if code, out := f.plan(); code != exitOK || !strings.Contains(out, "No changes. The host matches the spec.") || strings.Contains(out, "note:") {
		t.Errorf("with nothing to look up: code %d\n%s", code, out)
	}
}

// A cached disk that a VM has moved off goes, unless another VM is still on
// record as copied from it.
func TestDropSuperseded(t *testing.T) {
	f := newFixture(t)
	f.env.cacheDir = filepath.Join(f.dir, "images")
	if err := os.MkdirAll(f.env.cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const old, shared = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, name := range []string{old, shared} {
		if err := os.WriteFile(filepath.Join(f.env.cacheDir, name+".raw"), []byte("disk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.install()
	units, _ := filepath.Glob(filepath.Join(f.env.unitDir, "spawnah-*-vm-*.service"))
	for _, u := range units {
		data, err := os.ReadFile(u)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(u, []byte(strings.Replace(string(data), "\nSpec=", "\nBase="+shared+"\nSpec=", 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.out.Reset()
	f.env.dropSuperseded([]string{old, shared})
	if _, err := os.Stat(filepath.Join(f.env.cacheDir, old+".raw")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the disk nothing is copied from is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.env.cacheDir, shared+".raw")); err != nil {
		t.Errorf("a disk a VM is copied from was removed: %v", err)
	}
	if !strings.Contains(f.out.String(), "removed the cached disk "+old) {
		t.Errorf("nothing said: %s", f.out.String())
	}
}

// An encrypted login file is decrypted for a plan and gone afterwards.
func TestEncryptedAuthFile(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.env.tmpDir = t.TempDir()
	f.writeSpec("auth_file = \"/etc/spawnah/auth.cred\"\n" + spec)
	var plainPath, plainContent string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemd-vmspawn" {
			return nil, errors.New("not here")
		}
		if name != "systemd-creds" || strings.Join(args, " ") != "decrypt --no-ask-password --name= /etc/spawnah/auth.cred -" {
			t.Errorf("ran %s %q", name, args)
		}
		return []byte(`{"auths":{}}`), nil
	}
	f.env.digest = func(_ context.Context, _, authFile string) (string, error) {
		plainPath = authFile
		data, err := os.ReadFile(authFile)
		plainContent = string(data)
		return "", err
	}
	if code, out := f.plan(); code != exitOK {
		t.Fatalf("code %d\n%s", code, out)
	}
	if filepath.Dir(plainPath) != f.env.tmpDir || plainContent != `{"auths":{}}` {
		t.Errorf("the lookup was given %q holding %q", plainPath, plainContent)
	}
	if left, _ := filepath.Glob(filepath.Join(f.env.tmpDir, "*")); len(left) != 0 {
		t.Errorf("the plain copy outlived the command: %v", left)
	}

	f.env.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("no key") }
	f.env.digest = func(context.Context, string, string) (string, error) { return "sha256:x", nil }
	code, out := f.plan()
	if code != exitOK || !strings.Contains(out, "could not be decrypted") || !strings.Contains(out, "could not be checked") ||
		!strings.Contains(out, "note: not checked, as only root can: that auth_file decrypts; run it with sudo\n") {
		t.Errorf("plan, undecryptable: code %d\n%s", code, out)
	}
	f.env.root = true
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "\nauth_file /etc/spawnah/auth.cred could not be decrypted: no key\nhint: encrypt it again") {
		t.Errorf("plan as root, undecryptable: code %d\n%s", code, out)
	}
	f.out.Reset()
	if code := run(f.env, []string{"up", "-y", "-f", f.specPath}); code != exitError || !strings.Contains(f.out.String(), "could not be decrypted") || !strings.Contains(f.out.String(), "encrypt it again") {
		t.Errorf("up, undecryptable: code %d\n%s", code, f.out.String())
	}
}

// A start that systemd refused because it could not set up the unit's
// credentials is told apart from a command that failed.
func TestParseHealthSeesUndecryptableCredentials(t *testing.T) {
	shown := "NRestarts=4\n" +
		"ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-wait --state /x ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=exited ; status=243 }\n" +
		"ExecStartPre={ path=/usr/local/bin/spawnah ; argv[]=/usr/local/bin/spawnah internal cred-run --out /run/spawnah/lab-web/cred-t -- /bin/true ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"
	n, failed := parseHealth(shown)
	if n != 4 || len(failed) != 1 || failed[0].index != -1 || !strings.Contains(failed[0].how, "could not be decrypted") {
		t.Errorf("%d restarts, %+v", n, failed)
	}
}

// A unit changed by hand, or kept from starting at boot, is not what the
// spec asks for, and the plan says so.
func TestPlanSeesAUnitChangedByHand(t *testing.T) {
	f := newFixture(t)
	f.install()
	if code, out := f.plan(); code != exitOK {
		t.Fatalf("as installed: code %d\n%s", code, out)
	}
	path := filepath.Join(f.env.unitDir, "spawnah-lab-vm-web.service")
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(written), "TimeoutStopSec=120", "TimeoutStopSec=5", 1)
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := f.plan()
	if code != exitChanges || !strings.Contains(out, "~ vm.web  update: unit file (changed by hand since spawnah wrote it) (restarts the VM, disk kept)") {
		t.Errorf("edited: code %d\n%s", code, out)
	}
	if err := os.WriteFile(path, written, 0o644); err != nil {
		t.Fatal(err)
	}
	// A unit from before the sum was recorded has nothing to be held to.
	old := written[:strings.LastIndex(string(written), "Sum=")]
	if err := os.WriteFile(path, []byte(strings.Replace(string(old), "TimeoutStopSec=120", "TimeoutStopSec=5", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := f.plan(); code != exitOK {
		t.Errorf("no sum: code %d\n%s", code, out)
	}
	if err := os.WriteFile(path, written, 0o644); err != nil {
		t.Fatal(err)
	}

	f.env.systemd.(*fakeState).disabled = map[string]bool{"spawnah-lab-vm-web.service": true}
	code, out = f.plan()
	if code != exitChanges || !strings.Contains(out, "> vm.web  enable (running, but kept from starting at boot)") {
		t.Errorf("disabled: code %d\n%s", code, out)
	}
}

// plan and status say the same as JSON, for a program to read.
func TestJSONOutput(t *testing.T) {
	f := newFixture(t)
	f.out.Reset()
	code := run(f.env, []string{"plan", "--json", "-f", f.specPath})
	var p struct {
		Actions []struct {
			ID, Kind, Name, Op string
			LosesData          bool `json:"loses_data"`
		}
		Unchecked *int `json:"unchecked_images"`
	}
	if err := json.Unmarshal(f.out.Bytes(), &p); err != nil || code != exitChanges {
		t.Fatalf("plan --json: code %d, %v\n%s", code, err, f.out.String())
	}
	if len(p.Actions) != 2 || p.Unchecked == nil || p.Actions[1].ID != "vm.web" || p.Actions[1].Kind != "vm" ||
		p.Actions[1].Name != "web" || p.Actions[1].Op != "create" || p.Actions[1].LosesData {
		t.Errorf("plan --json: %+v", p)
	}

	f.install()
	f.out.Reset()
	if code := run(f.env, []string{"plan", "--json", "-f", f.specPath}); code != exitOK || !strings.Contains(f.out.String(), `"actions": []`) {
		t.Errorf("plan --json with nothing to do: code %d\n%s", code, f.out.String())
	}
	f.out.Reset()
	code = run(f.env, []string{"status", "--json", "-f", f.specPath})
	var s struct {
		Project   string
		Resources []struct{ ID, Kind, Name, State, Subnet string }
	}
	if err := json.Unmarshal(f.out.Bytes(), &s); err != nil || code != exitOK {
		t.Fatalf("status --json: code %d, %v\n%s", code, err, f.out.String())
	}
	if s.Project != "lab" || len(s.Resources) != 2 || s.Resources[0].Kind != "network" || s.Resources[0].Subnet == "" ||
		s.Resources[1].ID != "vm.web" || s.Resources[1].State == "" {
		t.Errorf("status --json: %+v", s)
	}
	f.out.Reset()
	if code := run(f.env, []string{"up", "--json", "-f", f.specPath}); code != exitError {
		t.Errorf("up --json: code %d\n%s", code, f.out.String())
	}
}

// A VM held to its guest's report is in trouble when it stops without one,
// however long it ran.
func TestGuestReportsItIsHealthy(t *testing.T) {
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	state := filepath.Join(dir, "trouble.json")
	t.Setenv("NOTIFY_SOCKET", "") // vm-run sets it for its child; put back after
	var stderr bytes.Buffer
	run := func(script string) int {
		return cmdInternal(env{stderr: &stderr, root: true}, []string{"vm-run", "--socket", filepath.Join(dir, "console"),
			"--trouble", state, "--healthy", "runner registered", "--", "/bin/sh", "-c", script})
	}
	if code := run("exit 0"); code != exitOK {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	tr, _ := readTrouble(state)
	if tr.Since.IsZero() || !strings.Contains(tr.Error, `without its guest having reported "runner registered"`) {
		t.Fatalf("after a run that reported nothing: %+v", tr)
	}

	// What vmspawn passes on of the guest's other statuses is not it.
	go func() {
		for _, said := range []string{"STATUS=VM running: Ready.\nREADY=1", "STATUS=VM running: runner registered"} {
			for range 100 {
				conn, err := net.Dial("unixgram", filepath.Join(dir, "notify"))
				if err == nil {
					_, _ = conn.Write([]byte(said))
					_ = conn.Close()
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	if code := run("sleep 2"); code != exitOK {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	if tr, _ := readTrouble(state); !tr.Since.IsZero() || !strings.Contains(stderr.String(), `the guest reported "runner registered"`) {
		t.Errorf("after a run that reported it: %+v\n%s", tr, stderr.String())
	}
}

func TestReplaceFlag(t *testing.T) {
	f := newFixture(t)
	f.install()
	runIt := func(args ...string) (int, string) {
		t.Helper()
		f.out.Reset()
		return run(f.env, append(args, "-f", f.specPath)), f.out.String()
	}
	code, out := runIt("plan", "--replace", "web")
	if code != exitChanges || !strings.Contains(out, "-/+ vm.web  replace: asked for with --replace (disk rebuilt, DATA ON IT IS LOST)") ||
		!strings.Contains(out, "Plan: 1 to replace.") {
		t.Errorf("plan: code %d\n%s", code, out)
	}
	code, out = runIt("plan", "--replace", "wbe")
	if code != exitError || !strings.Contains(out, "--replace wbe: the spec has no VM of that name") || !strings.Contains(out, "its VMs are: web") {
		t.Errorf("unknown name: code %d\n%s", code, out)
	}
	f.env.root = true
	code, out = runIt("up", "--replace", "web")
	if code != exitError || !strings.Contains(out, "This destroys the disk of 1 VM (vm.web)") || !strings.Contains(out, "nothing was changed") {
		t.Errorf("up without an answer: code %d\n%s", code, out)
	}
	if code, _ := runIt("destroy", "--replace", "web"); code != exitError {
		t.Errorf("destroy took --replace: code %d", code)
	}
}

func TestLabelSelector(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	both := spec + "[vm.web.labels]\nrole = \"web\"\n\n[vm.ci]\nimage = \"quay.io/fedora/fedora-bootc:45\"\nnetworks = [\"lan\"]\n[vm.ci.labels]\nrole = \"ci\"\n\n[vm.db]\nimage = \"quay.io/fedora/fedora-bootc:45\"\n"
	f.writeSpec(both)
	runIt := func(args ...string) (int, string) {
		t.Helper()
		f.out.Reset()
		return run(f.env, append(args, "-f", f.specPath)), f.out.String()
	}
	code, out := runIt("plan", "-l", "role=ci")
	if code != exitChanges || !strings.Contains(out, "vm.ci") || !strings.Contains(out, "network.lan") ||
		strings.Contains(out, "vm.web") || strings.Contains(out, "vm.db") {
		t.Errorf("plan -l: code %d\n%s", code, out)
	}
	f.install()
	// A VM taken out of the spec is not deleted with -l, nor is a network
	// changed under VMs that were not picked.
	f.writeSpec(strings.Replace(strings.Replace(both, "[vm.db]\nimage = \"quay.io/fedora/fedora-bootc:45\"\n", "", 1), "10.50.0.0/24", "10.51.0.0/24", 1))
	code, out = runIt("plan", "-l", "role=ci")
	if code != exitOK || strings.Contains(out, "vm.db") || strings.Contains(out, "~ network.lan") ||
		!strings.Contains(out, "network.lan is left as it is with -l") || !strings.Contains(out, "1 change(s) to their networks are left for a run without -l") {
		t.Errorf("plan -l after edits: code %d\n%s", code, out)
	}
	if code, out := runIt("status", "-l", "role=web"); code != exitOK || !strings.Contains(out, "vm.web") || strings.Contains(out, "vm.ci") {
		t.Errorf("status -l: code %d\n%s", code, out)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"plan", "-l", "role"}, `-l "role": not a label`},
		{[]string{"plan", "-l", "role=nope"}, "no VM or container of the spec has those labels"},
		{[]string{"plan", "-l", "role=ci", "--replace", "web"}, "--replace web: the VM is not one that -l picks out"},
	} {
		if code, out := runIt(tc.args...); code != exitError || !strings.Contains(out, tc.want) {
			t.Errorf("%v: code %d\n%s", tc.args, code, out)
		}
	}
	f.writeSpec(both)
	f.env.stdin = strings.NewReader("yes\n")
	if code, out := runIt("destroy", "-l", "role=ci"); code != exitOK || !strings.Contains(out, "This destroys the disk of 1 VM (vm.ci)") || strings.Contains(out, "network.lan") {
		t.Errorf("destroy -l: code %d\n%s", code, out)
	}
	left, _ := os.ReadDir(f.env.unitDir)
	var names []string
	for _, l := range left {
		names = append(names, l.Name())
	}
	if got := strings.Join(names, " "); got != "spawnah-lab-net-lan.service spawnah-lab-vm-db.service spawnah-lab-vm-web.service" {
		t.Errorf("units left: %s", got)
	}
}

func TestDiskFormat(t *testing.T) {
	dir := t.TempDir()
	qcow := filepath.Join(dir, "d.qcow2")
	header := append([]byte("QFI\xfb\x00\x00\x00\x03"), make([]byte, 96)...)
	if err := os.WriteFile(qcow, header, 0o600); err != nil {
		t.Fatal(err)
	}
	raw := filepath.Join(dir, "d.raw")
	if err := os.WriteFile(raw, []byte("boot sector"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, told, want, err string }{
		{qcow, `{"format":"qcow2","format-specific":{"type":"qcow2","data":{}}}`, "qcow2", ""},
		{raw, `{"format":"raw"}`, "raw", ""},
		{qcow, `{"format":"qcow2","backing-filename":"/etc/shadow"}`, "", "reads a backing file, /etc/shadow"},
		{qcow, `{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/dev/sda"}}}`, "", "keeps its data in another file, /dev/sda"},
		{qcow, `{"format":"qcow2","encrypted":true}`, "", "is encrypted"},
	} {
		run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			// Always told the format, and given a time to give up by.
			if _, ok := ctx.Deadline(); name != "qemu-img" || args[0] != "info" || !slices.Contains(args, "-f") || !ok {
				t.Fatalf("ran %s %v", name, args)
			}
			return []byte(tc.told), nil
		}
		got, err := diskFormat(context.Background(), run, tc.path)
		if got != tc.want && tc.err == "" || (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %q, %v", tc.told, got, err)
		}
	}
	// What the header says is refused before qemu-img is asked anything: a
	// file that names others, as a vmdk descriptor does, is never opened by
	// qemu at all.
	vmdk := filepath.Join(dir, "d.vmdk")
	if err := os.WriteFile(vmdk, []byte("# Disk DescriptorFile\nRW 8 FLAT \"/tmp/fifo\" 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backed := append([]byte("QFI\xfb\x00\x00\x00\x03\x00\x00\x00\x00\x00\x00\x00\x68"), make([]byte, 96)...)
	if err := os.WriteFile(qcow, backed, 0o600); err != nil {
		t.Fatal(err)
	}
	never := func(context.Context, string, ...string) ([]byte, error) { t.Fatal("qemu-img was run"); return nil, nil }
	if _, err := diskFormat(context.Background(), never, qcow); err == nil || !strings.Contains(err.Error(), "backing file") {
		t.Errorf("backing file in the header: %v", err)
	}
	if _, err := diskFormat(context.Background(), never, vmdk); err == nil || !strings.Contains(err.Error(), "a vmdk disk") {
		t.Errorf("vmdk descriptor: %v", err)
	}
}

// Unpacked images are listed, pruned, removed and superseded like disks, never
// while a container runs from one.
func TestImageTrees(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	const usedName, spareName, oldName = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc"
	mk := func(name, img string) string {
		dir := filepath.Join(f.env.cacheDir, "trees", name)
		if err := os.MkdirAll(filepath.Join(dir, "rootfs", "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		note := `{"image":"` + img + `","digest":"sha256:` + strings.Repeat(name[:1], 64) + `"}`
		if err := os.WriteFile(filepath.Join(dir, "image.json"), []byte(note), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	used, spare, old := mk(usedName, "docker.io/library/caddy:2"), mk(spareName, "docker.io/library/caddy:1"), mk(oldName, "x:1")
	cut := filepath.Join(f.env.cacheDir, "trees", ".unpack-1")
	half := filepath.Join(f.env.cacheDir, "trees", "dddddddddddddddddddddddddddddddd")
	for _, d := range []string{cut, half} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=web\nHash=x\nBase=" + usedName + "\nSpec={}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-web.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	images := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, append([]string{"images"}, args...)), f.out.String()
	}
	code, out := images()
	if code != exitOK || !strings.Contains(out, "UNPACKED") || !strings.Contains(out, usedName+"  docker.io/library/caddy:2 @aaaaaaaaaaaa") ||
		!strings.Contains(out, "lab/web") || strings.Contains(out, "dddd") {
		t.Errorf("list: code %d\n%s", code, out)
	}
	if code, out := images("rm", "aaaa"); code != exitError || !strings.Contains(out, "is an image containers run from: lab/web") {
		t.Errorf("rm of a used one: code %d\n%s", code, out)
	}
	f.env.dropSuperseded([]string{oldName, usedName})
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the superseded tree is still there: %v", err)
	}
	code, out = images("prune")
	if code != exitOK || !strings.Contains(out, "1 unpacked image(s) removed; 1 kept") {
		t.Errorf("prune: code %d\n%s", code, out)
	}
	for dir, want := range map[string]bool{used: true, spare: false, cut: false, half: false} {
		if _, err := os.Stat(dir); (err == nil) != want {
			t.Errorf("%s: there %t, want %t", dir, err == nil, want)
		}
	}
}

// A local image is asked of root's podman, so a rebuild is a move; another
// user's podman is not asked.
func TestPlanChecksImagesBuiltHere(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[vm.a]\nimage = \"localhost/os:1\"\n[container.web]\nimage = \"localhost/web:1\"\n")
	f.env.digest = func(context.Context, string, string) (string, error) { return "", errors.New("not asked") }
	var asked []string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		asked = append(asked, name+" "+strings.Join(args, " "))
		return []byte("sha256:" + strings.Repeat("d", 64) + "\n"), nil
	}
	cfg, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	f.env.root = true
	desired, unchecked := f.env.resolved(context.Background(), cfg, nil, resource.KindVM, resource.KindContainer)
	if unchecked != 0 || len(asked) != 2 || !strings.HasPrefix(asked[0], "podman image inspect --format {{.Digest}} -- localhost/") {
		t.Fatalf("unchecked %d, asked %q", unchecked, asked)
	}
	for _, d := range desired {
		if d.Kind != resource.KindNetwork && d.ImageDigest != "sha256:"+strings.Repeat("d", 64) {
			t.Errorf("%s: %q", d.ID(), d.ImageDigest)
		}
	}
	f.env.root = false
	asked = nil
	f.out.Reset()
	if _, unchecked := f.env.resolved(context.Background(), cfg, nil, resource.KindVM); unchecked != 1 || len(asked) != 0 ||
		!strings.Contains(f.out.String(), "only root's podman has the images spawnah builds from") {
		t.Errorf("not as root: unchecked %d, asked %q\n%s", unchecked, asked, f.out)
	}
}

// A unit written before images built here were checked has their digest
// filled in from the cache's note of what it was made from.
func TestBuiltHereFromTheCache(t *testing.T) {
	f := newFixture(t)
	f.env.cacheDir = t.TempDir()
	f.writeSpec("project = \"lab\"\n[vm.a]\nimage = \"localhost/os:1\"\n[vm.b]\nimage = \"quay.io/x/os:1\"\n[container.web]\nimage = \"localhost/web:1\"\n")
	cfg, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	disk := strings.Repeat("a", 32)
	for name, content := range map[string]string{
		disk + ".raw":  "disk",
		disk + ".json": `{"image":"localhost/os:1","digest":"sha256:old"}`,
	} {
		if err := os.WriteFile(filepath.Join(f.env.cacheDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tree := filepath.Join(f.env.cacheDir, image.TreeDir, strings.Repeat("b", 32))
	if err := os.MkdirAll(filepath.Join(tree, "rootfs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "image.json"), []byte(`{"image":"localhost/web:1","digest":"sha256:ct"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	existing := []host.Existing{
		{Kind: resource.KindVM, Name: "a", Base: disk},
		{Kind: resource.KindVM, Name: "b", Base: disk},
		{Kind: resource.KindContainer, Name: "web", Base: strings.Repeat("b", 32)},
		{Kind: resource.KindVM, Name: "a", Base: disk, ImageDigest: "sha256:kept"},
	}
	f.env.builtHere(cfg, existing)
	for i, want := range []string{"sha256:old", "", "sha256:ct", "sha256:kept"} {
		if existing[i].ImageDigest != want {
			t.Errorf("%d %s: %q, want %q", i, existing[i].ID(), existing[i].ImageDigest, want)
		}
	}
}

func TestSweepAuthFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	live := write(fmt.Sprintf("spawnah-auth-pid-%d-live", os.Getpid()))
	dead := write("spawnah-auth-pid-2147483646-dead")
	recent := write("spawnah-auth-old")
	aged := write("spawnah-auth-aged")
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(aged, past, past); err != nil {
		t.Fatal(err)
	}
	sweepAuthFiles(dir)
	if _, err := os.Stat(live); err != nil {
		t.Error("removed a file this process still has")
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("dead process: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Error("removed a recent file with no process in its name")
	}
	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("aged file: %v", err)
	}
}

// On a host whose vmspawn is too old, check fails and plan and up refuse
// every VM's unit.
func TestOlderVMSpawn(t *testing.T) {
	f := newFixture(t)
	probes := 0
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemd-vmspawn" && args[0] == "--version":
			probes++
			return []byte("systemd 259 (259.10-1.fc44)\n"), nil
		case name == "systemd-vmspawn":
			return []byte("/usr/share/qemu/firmware/50-edk2-ovmf-nosb.json\n"), nil
		}
		return nil, errors.New("not found")
	}
	if code := cmdCheck(f.env); code != exitError ||
		!strings.Contains(f.out.String(), "failed   systemd-vmspawn       this host's systemd-vmspawn is systemd 259, and spawnah needs 262 or later: upgrade systemd") {
		t.Errorf("check: code %d\n%s", code, f.out)
	}

	// A version that cannot be read is a warning, as plan and up go on.
	older := f.env.run
	f.env.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemd-vmspawn" && args[0] == "--version" {
			return []byte("vmspawn from somewhere\n"), nil
		}
		return older(ctx, name, args...)
	}
	f.out.Reset()
	cmdCheck(f.env)
	if !strings.Contains(f.out.String(), "warn     systemd-vmspawn       systemd-vmspawn --version says \"vmspawn from somewhere\", not a systemd release; spawnah needs systemd 262 or later\n") {
		t.Errorf("unreadable version:\n%s", f.out)
	}
	f.env.run = older
	f.out.Reset()

	f.writeSpec(spec + "secure_boot = true\n")
	f.out.Reset()
	code := run(f.env, []string{"plan", "-f", f.specPath})
	if out := f.out.String(); code != exitError ||
		!strings.Contains(out, "vm.web: this host's systemd-vmspawn is systemd 259, and spawnah needs 262 or later\nhint: upgrade systemd") ||
		!strings.Contains(out, "1 VM(s) need a newer systemd-vmspawn than this host's") {
		t.Errorf("plan: code %d\n%s", code, out)
	}

	// up names a refused VM before any question, and does not ask about it.
	f.env.root = true
	f.install()
	f.writeSpec(spec + "secure_boot = true\ndisk = \"40G\"\n")
	f.out.Reset()
	probes = 0
	code = run(f.env, []string{"up", "-f", f.specPath})
	if out := f.out.String(); code != exitError || probes != 1 || strings.Contains(out, "Type \"yes\"") ||
		!strings.Contains(out, "vm.web: this host's systemd-vmspawn is systemd 259") {
		t.Errorf("up: code %d, %d probes\n%s", code, probes, out)
	}

	// Nothing that writes a VM's unit: vmspawn is not asked.
	f.writeSpec(spec + "secure_boot = true\n")
	probes = 0
	f.out.Reset()
	if code := run(f.env, []string{"plan", "-f", f.specPath}); code != exitOK || probes != 0 {
		t.Errorf("no-op plan: code %d, %d probes\n%s", code, probes, f.out)
	}
}

func TestFirewalldZones(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(spec + "\n[network.out]\nsubnet = \"10.51.0.0/24\"\n\n[network.seg]\nmode = \"switch\"\n")
	f.install()
	lan, out := resource.BridgeName("lab", "lan"), resource.BridgeName("lab", "out")
	zones := map[string]string{lan: "spawnah", out: "spawnah"}
	firewalld, denied := "active\n", false
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "systemctl":
			return []byte(firewalld), nil
		case "firewall-cmd":
			if denied {
				return nil, &commandError{name: name, action: args[0], err: errors.New("exit status 126"), output: "Authorization failed."}
			}
			if z, ok := zones[strings.TrimPrefix(args[0], "--get-zone-of-interface=")]; ok {
				return []byte(z + "\n"), nil
			}
			return nil, &commandError{name: name, action: args[0], err: errors.New("exit status 2"), output: "no zone"}
		}
		return nil, errors.New("not found")
	}
	check := func() (string, error) { return firewalldZones(context.Background(), f.env) }

	if got, err := check(); err != nil || got != lan+", "+out+" in spawnah" && got != out+", "+lan+" in spawnah" {
		t.Errorf("in spawnah's zone: %q %v", got, err)
	}
	// One an admin put elsewhere is said, not warned of.
	zones[lan] = "trusted"
	if got, err := check(); err != nil || !strings.Contains(got, lan+" in trusted") || !strings.Contains(got, out+" in spawnah") {
		t.Errorf("an admin's zone: %q %v", got, err)
	}
	delete(zones, out)
	if _, err := check(); !errors.As(err, new(warning)) || !strings.Contains(err.Error(), out+" in no zone") {
		t.Errorf("in none: %v", err)
	}
	// One that is not running has no bridge to be in a zone.
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-net-out.service": true}
	if got, err := check(); err != nil || got != lan+" in trusted" {
		t.Errorf("stopped: %q %v", got, err)
	}
	denied = true
	if _, err := check(); !errors.As(err, new(warning)) || !strings.Contains(err.Error(), "could not ask firewalld (Authorization failed.); run check as root") {
		t.Errorf("denied: %v", err)
	}
	firewalld = "inactive\n"
	if got, err := check(); err != nil || got != "firewalld is not running" {
		t.Errorf("not running: %q %v", got, err)
	}
}

// -e picks out one environment's VMs, and the VMs of several can share a name.
func TestEnvSelector(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(`project = "lab"
[env.staging.network.lan]
subnet = "10.70.0.0/24"
[env.staging.vm.web]
image = "quay.io/fedora/fedora-bootc:45"
networks = ["lan"]
[env.prod.network.lan]
subnet = "10.71.0.0/24"
[env.prod.vm.web]
image = "quay.io/fedora/fedora-bootc:45"
networks = ["lan"]
`)
	f.out.Reset()
	code := run(f.env, []string{"plan", "-e", "prod", "-f", f.specPath})
	if out := f.out.String(); code != exitChanges || !strings.Contains(out, "vm.prod-web") || !strings.Contains(out, "network.prod-lan") ||
		strings.Contains(out, "staging") {
		t.Errorf("plan -e prod: code %d\n%s", code, out)
	}
	f.out.Reset()
	if code := run(f.env, []string{"plan", "-e", "prod=x", "-f", f.specPath}); code == exitOK || !strings.Contains(f.out.String(), "want an environment's name") {
		t.Errorf("-e with =: code %d\n%s", code, f.out)
	}
}

// A refresh restarts a running container whose image alone moved, and leaves
// a stopped one, and any other change, to up.
func TestRefreshesContainers(t *testing.T) {
	ct := &resource.Resource{Kind: resource.KindContainer, Name: "mirror", Container: &resource.Container{}}
	manual := &resource.Resource{Kind: resource.KindContainer, Name: "mirror", Container: &resource.Container{Manual: true}}
	for _, tc := range []struct {
		name string
		a    plan.Action
		want bool
	}{
		{"running", plan.Action{Op: plan.Update, Desired: ct, Existing: &host.Existing{Active: true}, ImageOnly: true}, true},
		{"stopped", plan.Action{Op: plan.Update, Desired: ct, Existing: &host.Existing{}, ImageOnly: true}, false},
		{"kept down", plan.Action{Op: plan.Update, Desired: ct, Existing: &host.Existing{Active: true, Disabled: true}, ImageOnly: true}, false},
		{"started by hand", plan.Action{Op: plan.Update, Desired: manual, Existing: &host.Existing{Active: true, Disabled: true}, ImageOnly: true}, true},
		{"by hand, stopped", plan.Action{Op: plan.Update, Desired: manual, Existing: &host.Existing{Disabled: true}, ImageOnly: true}, false},
		{"other change", plan.Action{Op: plan.Update, Desired: ct, Existing: &host.Existing{Active: true}}, false},
		{"ephemeral VM", plan.Action{Op: plan.Refresh}, true},
		{"ephemeral VM & other ports", plan.Action{Op: plan.Refresh, Desired: &resource.Resource{Kind: resource.KindVM, VM: &resource.VM{Ports: []string{"80:80"}}},
			Existing: &host.Existing{Active: true}}, false},
	} {
		if got := refreshes(tc.a); got != tc.want {
			t.Errorf("%s: refreshes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A data disk whose VM is gone goes with the project, and is said and asked
// about first: a destroy that finds no VM is no "No changes".
func TestDestroyAsksAboutLeftDataDisks(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	runIt := func(args ...string) (int, string) {
		t.Helper()
		f.out.Reset()
		return run(f.env, append(args, "-f", f.specPath)), f.out.String()
	}
	left := resource.DataPath("lab", "old")
	own := resource.DataPath("lab", "web")
	for _, v := range []string{left, own} {
		p := filepath.Join(f.env.dataRoot, v)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	there := func(v string) bool {
		_, err := os.Stat(filepath.Join(f.env.dataRoot, v))
		return err == nil
	}
	code, out := runIt("destroy")
	if code != exitError || strings.Contains(out, "No changes") || !strings.Contains(out, "   - "+left+"  delete (a data disk its VM left, DATA ON IT IS LOST)") ||
		!strings.Contains(out, "Plan: 2 to delete.") ||
		!strings.Contains(out, "This destroys 2 data disks left by VMs that are gone") || !strings.Contains(out, "nothing was changed") {
		t.Errorf("no VMs, no answer: code %d\n%s", code, out)
	}
	if !there(left) || !there(own) {
		t.Fatal("a data disk was removed without an answer")
	}

	// One whose VM is destroyed with it is said once, as the VM's.
	f.install()
	code, out = runIt("destroy")
	if code != exitError || strings.Count(out, own) != 0 || !strings.Contains(out, "This destroys the disk of 1 VM (vm.web) and 1 data disk left by a VM that is gone ("+left+")") {
		t.Errorf("with the VM: code %d\n%s", code, out)
	}
	f.env.stdin = strings.NewReader("yes\n")
	if code, out := runIt("destroy"); code != exitOK || there(left) {
		t.Errorf("answered yes: code %d, left there %v\n%s", code, there(left), out)
	}
}

// A VM whose refresh fails holds up neither the others nor the removal of the
// cached disks they moved off, under refresh and up alike.
func TestRefreshOneVMFailsTheRestAreDone(t *testing.T) {
	for _, cmd := range []string{"refresh", "up"} {
		t.Run(cmd, func(t *testing.T) { testOneVMFailsTheRestAreDone(t, cmd) })
	}
}

func testOneVMFailsTheRestAreDone(t *testing.T, cmd string) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	f.writeSpec("project = \"lab\"\n[vm.a]\nimage = \"quay.io/example/a:1\"\nephemeral = true\n" +
		"[vm.b]\nimage = \"quay.io/example/b:1\"\nephemeral = true\n")
	oldDigest, now := "sha256:"+strings.Repeat("0", 64), "sha256:"+strings.Repeat("a", 64)
	f.env.digest = func(context.Context, string, string) (string, error) { return now, nil }
	if err := os.MkdirAll(f.env.cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	olds := map[string]string{"a": strings.Repeat("a", 32), "b": strings.Repeat("b", 32)}
	for _, r := range resource.FromConfig(c) {
		r.ImageDigest, r.Base = oldDigest, olds[r.Name]
		if err := os.WriteFile(filepath.Join(f.env.cacheDir, r.Base+".raw"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(f.env.dataRoot, resource.VMDir("lab", r.Name)), 0o700); err != nil {
			t.Fatal(err)
		}
		file := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir})
		if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case args[0] == "pull" && args[len(args)-1] == "quay.io/example/b:1":
			return nil, errors.New("registry said no")
		case args[0] == "pull":
			return nil, nil
		case args[0] == "image":
			return []byte(now + " id-" + now[7:19] + "\n"), nil
		case args[0] == "run":
			return nil, nil
		}
		return nil, errors.New("unexpected " + name)
	}
	f.out.Reset()
	code := run(f.env, []string{cmd, "-y", "-f", f.specPath})
	out := f.out.String()
	if code != exitError {
		t.Fatalf("code %d\n%s", code, out)
	}
	if strings.Contains(out, "vm.a: vm.b:") {
		t.Errorf("vm.b's failure is reported as vm.a's:\n%s", out)
	}
	if n := strings.Count(out, "registry said no"); n != 1 {
		t.Errorf("vm.b's failure is said %d times, want once:\n%s", n, out)
	}
	if !strings.Contains(out, "vm.b: ") {
		t.Errorf("vm.b's failure is not named as vm.b's:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(f.env.cacheDir, olds["a"]+".raw")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("vm.a was refreshed, but the cached disk it moved off is kept: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(f.env.cacheDir, olds["b"]+".raw")); err != nil {
		t.Errorf("vm.b's refresh failed, but the cached disk it is still on is gone: %v\n%s", err, out)
	}
}

// Every problem a refresh meets is said with what to do about it, those found
// before anything is done and those met on the way.
func TestRefreshSaysEveryProblem(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	key := filepath.Join(f.dir, "key")
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.writeSpec("project = \"lab\"\n[vm_template.job]\nimage = \"quay.io/example/os:1\"\nephemeral = true\n" +
		"inject.credentials = { key = \"" + key + "\" }\n[vm.a]\ntemplate = \"job\"\n[vm.b]\ntemplate = \"job\"\n")
	f.installAs("sha256:" + strings.Repeat("a", 64))
	f.env.digest = func(context.Context, string, string) (string, error) { return "sha256:" + strings.Repeat("b", 64), nil }
	f.env.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("registry said no") }
	refresh := func() string {
		t.Helper()
		f.out.Reset()
		if code := run(f.env, []string{"refresh", "-f", f.specPath}); code != exitError || strings.Contains(f.out.String(), "Done.") {
			t.Errorf("code %d\n%s", code, f.out)
		}
		return f.out.String()
	}
	const last = "spawnah: the refresh was not done in full: 2 problem(s), above\n"
	out := refresh()
	for _, vm := range []string{"vm.a", "vm.b"} {
		if !strings.Contains(out, "\n"+vm+": pulling quay.io/example/os:1: registry said no\nhint: check the image name") {
			t.Errorf("%s, met on the way:\n%s", vm, out)
		}
	}
	if !strings.HasSuffix(out, last) {
		t.Errorf("met on the way:\n%s", out)
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	const why = "is not a file that is there\nhint: create it, or take the credential out of the spec\n"
	want := "\nvm.a: credential \"key\": " + key + " " + why + "vm.b: credential \"key\": " + key + " " + why + last
	if out := refresh(); !strings.HasSuffix(out, want) {
		t.Errorf("found beforehand:\n%s\nwant at its end:\n%s", out, want)
	}
	// One alone is the error itself.
	f.writeSpec("project = \"lab\"\n[vm.a]\nimage = \"quay.io/example/os:1\"\nephemeral = true\ninject.credentials = { key = \"" + key + "\" }\n")
	if out := refresh(); !strings.HasSuffix(out, "\nspawnah: vm.a: credential \"key\": "+key+" "+why) {
		t.Errorf("one:\n%s", out)
	}
	// So is one that is no VM's: the disk cache cannot be locked.
	f.env.cacheDir = filepath.Join(f.dir, "images")
	lock := filepath.Join(f.env.cacheDir, ".lock")
	if err := os.MkdirAll(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	if out := refresh(); !strings.HasSuffix(out, "\nspawnah: open "+lock+": is a directory\n") {
		t.Errorf("the cache's lock:\n%s", out)
	}
}

// VMs of one image name share one cached disk, through a refresh as when they
// are made, and one of another name for the same image has a disk of its own.
// images shows whose each is, and prune keeps both.
func TestCachedDiskSharedByName(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	f.writeSpec("project = \"lab\"\n[vm.a]\nimage = \"quay.io/example/os:1\"\nephemeral = true\n" +
		"[vm.b]\nimage = \"quay.io/example/os:1\"\nephemeral = true\n[vm.c]\nimage = \"quay.io/example/os:stable\"\nephemeral = true\n")
	now := "sha256:" + strings.Repeat("a", 64)
	f.env.digest = func(context.Context, string, string) (string, error) { return now, nil }
	var installed []string
	f.env.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "image":
			return []byte(now + " id-" + now[7:19] + "\n"), nil
		case "run":
			installed = append(installed, args[slices.Index(args, "--target-imgref")+1])
		}
		return nil, nil
	}
	in := func(args ...string) string {
		t.Helper()
		f.out.Reset()
		installed = nil
		if code := run(f.env, args); code != exitOK {
			t.Fatalf("%q: code %d\n%s", args, code, f.out.String())
		}
		return f.out.String()
	}
	for _, c := range []struct{ cmd, digest string }{{"up", "a"}, {"refresh", "b"}} {
		now = "sha256:" + strings.Repeat(c.digest, 64)
		out := in(c.cmd, "-y", "-f", f.specPath)
		if strings.Join(installed, " ") != "quay.io/example/os:1 quay.io/example/os:stable" {
			t.Errorf("%s: built disks for %q\n%s", c.cmd, installed, out)
		}
		out = in("images")
		if strings.Count(out, "quay.io/") != 2 || !regexp.MustCompile(`quay.io/example/os:1 .* lab/a, lab/b\n`).MatchString(out) ||
			!regexp.MustCompile(`quay.io/example/os:stable .* lab/c\n`).MatchString(out) {
			t.Errorf("after %s:\n%s", c.cmd, out)
		}
		if out := in("images", "prune"); !strings.Contains(out, "0 disk(s) removed") || !strings.Contains(out, "2 kept") {
			t.Errorf("prune after %s:\n%s", c.cmd, out)
		}
	}
}
