// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

func TestStartStop(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.dataRoot = t.TempDir()
	vms := "project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.db]\nimage = \"y\"\nnetworks = [\"lan\"]\n[vm.manual]\nimage = \"y\"\nautostart = false\n"
	f.writeSpec(vms)
	f.install()
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=web\nHash=x\nBase=t1\nSpec={}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-web.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	f.writeSpec(vms + "[container.web]\nimage = \"x\"\n")
	sd := f.env.systemd.(*fakeState)
	call := func(args ...string) (int, []string) {
		t.Helper()
		f.out.Reset()
		sd.calls = nil
		return run(f.env, append(args[:1:1], append([]string{"-f", f.specPath}, args[1:]...)...)), sd.calls
	}

	f.env.cacheDir = "/cache"
	made := []string{
		filepath.Join(f.env.dataRoot, resource.VMDir("lab", "db"), "disk.raw"),
		filepath.Join(f.env.dataRoot, resource.VMDir("lab", "manual"), "disk.raw"),
		filepath.Join(f.env.dataRoot, "/cache/trees/t1/image.json"),
	}
	for _, p := range made {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A VM in trouble is not held back once someone starts it.
	trouble := filepath.Join(f.env.dataRoot, resource.TroubleFile("lab", "manual"))
	if err := os.MkdirAll(filepath.Dir(trouble), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trouble, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code, calls := call("stop", "web", "db", "web"); code != exitOK || !slices.Equal(calls, []string{
		"stop spawnah-lab-ct-web.service", "disable spawnah-lab-ct-web.service",
		"stop spawnah-lab-vm-db.service", "disable spawnah-lab-vm-db.service",
	}) {
		t.Errorf("stop: code %d, %q\n%s", code, calls, f.out)
	}

	// One that is running is only kept starting at boot.
	if code, calls := call("start", "db"); code != exitOK || !slices.Equal(calls, []string{"enable spawnah-lab-vm-db.service"}) {
		t.Errorf("start running: code %d, %q\n%s", code, calls, f.out)
	}
	sd.stopped = map[string]bool{"spawnah-lab-vm-db.service": true, "spawnah-lab-vm-manual.service": true}
	// Its network, which down kept from starting at boot, is enabled too.
	sd.disabled = map[string]bool{"spawnah-lab-net-lan.service": true}
	if code, calls := call("start", "db"); code != exitOK || !slices.Equal(calls, []string{
		"enable spawnah-lab-net-lan.service", "enable spawnah-lab-vm-db.service", "start spawnah-lab-vm-db.service",
	}) {
		t.Errorf("start: code %d, %q\n%s", code, calls, f.out)
	}
	// One started by hand is not made to start at boot.
	if code, calls := call("start", "manual"); code != exitOK || !slices.Equal(calls, []string{"start spawnah-lab-vm-manual.service"}) {
		t.Errorf("start manual: code %d, %q\n%s", code, calls, f.out)
	}
	if _, err := os.Stat(trouble); !os.IsNotExist(err) {
		t.Errorf("still in trouble: %v", err)
	}
	if code, calls := call("restart", "web", "manual"); code != exitOK || !slices.Equal(calls, []string{
		"enable spawnah-lab-ct-web.service", "restart spawnah-lab-ct-web.service",
		"restart spawnah-lab-vm-manual.service",
	}) {
		t.Errorf("restart: code %d, %q\n%s", code, calls, f.out)
	}

	// One whose disk has gone is up's to make again; the rest are done.
	if err := os.Remove(made[0]); err != nil {
		t.Fatal(err)
	}
	if code, calls := call("restart", "db", "web"); code != exitError || !slices.Equal(calls, []string{
		"enable spawnah-lab-ct-web.service", "restart spawnah-lab-ct-web.service",
	}) || !strings.Contains(f.out.String(), "vm.db: its disk is not there") || !strings.Contains(f.out.String(), "restart failed for vm.db\n") {
		t.Errorf("disk gone: code %d, %q\n%s", code, calls, f.out)
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"start"}, "start takes the VMs and containers to start"},
		{[]string{"stop", "nope"}, `no VM or container "nope" in the spec`},
		{[]string{"restart", "-l", "a=b", "db"}, "flag provided but not defined: -l"},
	} {
		if code, calls := call(c.args...); code != exitError || len(calls) != 0 || !strings.Contains(f.out.String(), c.want) {
			t.Errorf("%q: code %d, %q\n%s", c.args, code, calls, f.out)
		}
	}

	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n[vm.new]\nimage = \"y\"\n")
	if code, calls := call("start", "db", "new"); code != exitError || len(calls) != 0 || !strings.Contains(f.out.String(), "new has not been made on this host") {
		t.Errorf("not made: code %d, %q\n%s", code, calls, f.out)
	}

	f.env.root = false
	if code, _ := call("stop", "db"); code != exitError || !strings.Contains(f.out.String(), "stop must be run as root") {
		t.Errorf("not root: code %d\n%s", code, f.out)
	}
}

// A network that has just failed to start, which takes it some twenty seconds,
// is not tried again for each of the others on it.
func TestStartTriesAFailedNetworkOnce(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = "/cache"
	f.writeSpec("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[network.dmz]\nsubnet = \"10.51.0.0/24\"\n" +
		"[vm.a]\nimage = \"y\"\nnetworks = [\"lan\"]\n[vm.b]\nimage = \"y\"\nnetworks = [\"dmz\", \"lan\"]\n[vm.c]\nimage = \"y\"\nnetworks = [\"dmz\"]\n")
	f.install()
	for _, name := range []string{"a", "b", "c"} {
		p := filepath.Join(f.env.dataRoot, resource.VMDir("lab", name), "disk.raw")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const lan, a, c = "spawnah-lab-net-lan.service", "spawnah-lab-vm-a.service", "spawnah-lab-vm-c.service"
	sd := f.env.systemd.(*fakeState)
	sd.stopped = map[string]bool{a: true, "spawnah-lab-vm-b.service": true, c: true}
	sd.failed = map[string]bool{lan: true}
	rest := []string{"enable " + c, "start " + c}
	for _, tc := range []struct {
		failOn string
		want   []string
	}{
		{"start " + lan, append([]string{"start " + lan}, rest...)},
		// Or it fails as what a's own start brings up.
		{"start " + a, append([]string{"start " + lan, "enable " + a, "start " + a}, rest...)},
	} {
		sd.failOn = tc.failOn
		code, out, calls := f.do("start", "-f", f.specPath, "a", "b", "c")
		if code != exitError || !slices.Equal(calls, tc.want) || !strings.Contains(out, "network.lan: ") ||
			!strings.Contains(out, "journalctl -e -u "+lan) || !strings.Contains(out, "start failed for vm.a, vm.b\n") {
			t.Errorf("%s fails: code %d, %q\n%s", tc.failOn, code, calls, out)
		}
	}
}

// Stopped until the next boot, a VM or container is left enabled, or not, as it
// was, and nothing but a start that was asked for undoes it.
func TestStopUntilBoot(t *testing.T) {
	const web, run1, keep, manual, app = "spawnah-lab-vm-web.service", "spawnah-lab-vm-run1.service", "spawnah-lab-vm-keep.service",
		"spawnah-lab-vm-manual.service", "spawnah-lab-ct-app.service"
	for _, spec := range []bool{false, true} {
		f := checkFixture(t)
		sd := f.env.systemd.(*fakeState)
		args := func(cmd string, more ...string) []string {
			if spec {
				return append([]string{cmd, "-f", f.specPath}, more...)
			}
			return append([]string{cmd}, more...)
		}
		names := []string{"web", "run1", "keep", "manual"}
		if !spec {
			names = append(names, "app")
		}
		// The worst that systemd can have to say of them afterwards: web had
		// powered itself off, and the others were waiting for their next start, or
		// for one that could not be carried out.
		sd.detail = map[string]string{web: shownEndedItself, run1: stopped(shownBetween), keep: stopped(shownStranded),
			manual: shownStopped, app: stopped(shownBackOff)}
		f.writeTrouble("run1", trouble{Error: "no report"})
		sd.stopped = map[string]bool{web: true, run1: true, keep: true, manual: true, app: !spec}
		if spec {
			delete(sd.detail, app)
		}
		if code, out, _ := f.do("status", "--check"); code != exitChanges || !strings.Contains(out, "vm.web has powered itself off") {
			t.Fatalf("spec %v: before: code %d\n%s", spec, code, out)
		}

		var want []string
		for _, u := range []string{web, run1, keep, manual, app}[:len(names)] {
			want = append(want, "stop "+u)
		}
		code, out, calls := f.do(args("stop", append([]string{"--until-boot"}, names...)...)...)
		if code != exitOK || !slices.Equal(calls, want) ||
			!strings.Contains(out, "vm.web: stopped, and starts again at the next boot\n") ||
			!strings.Contains(out, "vm.manual: stopped; it does not start at boot, and --until-boot leaves that as it was\n") ||
			strings.Count(out, "at the next boot") != len(names)-1 {
			t.Errorf("spec %v: code %d, %q\n%s", spec, code, calls, out)
		}
		if _, err := os.Stat(filepath.Join(f.env.dataRoot, resource.TroubleFile("lab", "run1"))); !os.IsNotExist(err) {
			t.Errorf("spec %v: still in trouble: %v", spec, err)
		}
		if code, out, _ := f.do(args("status", "--check")...); strings.Contains(out, "vm.web") || strings.Contains(out, "vm.run1") || !spec && code != exitOK {
			t.Errorf("spec %v: after: code %d\n%s", spec, code, out)
		}
		// Nor does its network have to be up for it.
		const lan = "spawnah-lab-net-lan.service"
		sd.stopped[lan], sd.detail[lan] = true, shownStopped
		if _, out, _ := f.do("status", "--check"); strings.Contains(out, "network.lan") {
			t.Errorf("spec %v: its network: %s", spec, out)
		}
		delete(sd.stopped, lan)
		delete(sd.detail, lan)

		// The plan has it to start, as after any stop.
		if code, out, _ := f.do("plan", "-f", f.specPath); code != exitChanges || !strings.Contains(out, "vm.web") || !strings.Contains(out, "start (stopped)") {
			t.Errorf("spec %v: plan: code %d\n%s", spec, code, out)
		}

		// Started since, by whatever it was, it is as any other again.
		sd.detail[web] = strings.Replace(shownEndedItself, "InactiveExitTimestampMonotonic=3482853", "InactiveExitTimestampMonotonic=4482853", 1)
		if code, out, _ := f.do("status", "--check"); code != exitChanges || !strings.Contains(out, "vm.web has powered itself off") {
			t.Errorf("spec %v: started since: code %d\n%s", spec, code, out)
		}
	}

	f := checkFixture(t)
	for _, verb := range []string{"start", "restart"} {
		if code, out, calls := f.do(verb, "--until-boot", "web"); code != exitError || len(calls) != 0 || !strings.Contains(out, "flag provided but not defined: -until-boot") {
			t.Errorf("%s: code %d, %q\n%s", verb, code, calls, out)
		}
	}
	f.env.systemd.(*fakeState).failOn = "stop " + web
	x := host.Existing{UnitPath: web}
	if code, out, _ := f.do("stop", "--until-boot", "web"); code != exitError || strings.Contains(out, "next boot") || f.env.stoppedUntilBoot(t.Context(), x) {
		t.Errorf("a stop that fails: code %d\n%s", code, out)
	}
}

// A refresh, which a timer runs, gives an ephemeral VM stopped until the next
// boot its new disk and leaves it stopped, though it is enabled; up starts it.
func TestRefreshLeavesAVMStoppedUntilBoot(t *testing.T) {
	const run1 = "spawnah-lab-vm-run1.service"
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	f.writeSpec("project = \"lab\"\n[vm.run1]\nimage = \"quay.io/example/a:1\"\nephemeral = true\n")
	c, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	r := resource.FromConfig(c)[0]
	r.ImageDigest = "sha256:" + strings.Repeat("0", 64)
	file := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir})
	if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(f.env.dataRoot, resource.VMDir("lab", "run1"), "disk.raw")
	if err := os.MkdirAll(filepath.Dir(disk), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disk, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	moved := func(to string) {
		now := "sha256:" + strings.Repeat(to, 64)
		f.env.digest = func(context.Context, string, string) (string, error) { return now, nil }
		f.env.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "image" {
				return []byte(now + " id-" + now[7:19] + "\n"), nil
			}
			return nil, nil
		}
	}
	sd := f.env.systemd.(*fakeState)
	sd.stopped = map[string]bool{run1: true}
	sd.detail = map[string]string{run1: stopped(shownBetween)}
	if code, out, _ := f.do("stop", "-f", f.specPath, "--until-boot", "run1"); code != exitOK {
		t.Fatalf("stop: code %d\n%s", code, out)
	}
	starts := []string{"enable " + run1, "start " + run1}
	moved("a")
	if code, out, calls := f.do("refresh", "-f", f.specPath); code != exitOK || len(calls) != 0 || !strings.Contains(out, "vm.run1: putting a new disk by") {
		t.Errorf("refresh: code %d, %q\n%s", code, calls, out)
	}
	if code, out, calls := f.do("up", "-f", f.specPath); code != exitOK || !slices.Equal(calls, starts) {
		t.Errorf("up: code %d, %q\n%s", code, calls, out)
	}
	// Started since and down again, it is as any other that is not up.
	sd.detail[run1] = stopped(shownMaxUptime)
	moved("b")
	if code, out, calls := f.do("refresh", "-f", f.specPath); code != exitOK || !slices.Equal(calls, starts) {
		t.Errorf("refresh once started: code %d, %q\n%s", code, calls, out)
	}
}
