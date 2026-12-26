// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
)

// noSpecFixture is a host with two projects installed, in a directory with no
// spec: web is a container, db is a VM in both projects, manual is started by
// hand and old is of a spawnah that recorded no spec.
func noSpecFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = "/cache"
	f.writeSpec("project = \"ci\"\n[vm.db]\nimage = \"y\"\n[vm.only]\nimage = \"y\"\n")
	f.install()
	f.writeSpec("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.db]\nimage = \"y\"\nmemory = \"3G\"\nnetworks = [\"lan\"]\nlog_console = true\n" +
		"[vm.manual]\nimage = \"y\"\nautostart = false\n")
	f.install()
	for name, record := range map[string]string{
		"spawnah-lab-ct-web.service": "Kind=ct\nName=web\nHash=x\nBase=t1\nSpec={}\n",
		"spawnah-lab-ct-job.service": "Kind=ct\nName=job\nHash=x\nBase=t1\nSpec={\"manual\":true}\n",
		"spawnah-lab-vm-old.service": "Kind=vm\nName=old\nHash=x\n",
	} {
		unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\n" + record
		if err := os.WriteFile(filepath.Join(f.env.unitDir, name), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{
		resource.VMDir("lab", "db") + "/disk.raw", resource.VMDir("lab", "manual") + "/disk.raw",
		resource.VMDir("lab", "old") + "/disk.raw", resource.VMDir("ci", "only") + "/disk.raw", "/cache/trees/t1/image.json",
	} {
		p = filepath.Join(f.env.dataRoot, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(t.TempDir())
	return f
}

func (f *fixture) do(args ...string) (int, string, []string) {
	f.out.Reset()
	sd := f.env.systemd.(*fakeState)
	sd.calls = nil
	return run(f.env, args), f.out.String(), sd.calls
}

// With no spec, start and restart go by the autostart the unit records: a VM
// or container started by hand is never made to start at boot.
func TestStartStopWithoutSpec(t *testing.T) {
	f := noSpecFixture(t)
	sd := f.env.systemd.(*fakeState)
	const db, manual, web, job = "spawnah-lab-vm-db.service", "spawnah-lab-vm-manual.service", "spawnah-lab-ct-web.service", "spawnah-lab-ct-job.service"
	sd.stopped = map[string]bool{db: true, manual: true, web: true, job: true}
	sd.disabled = map[string]bool{"spawnah-lab-net-lan.service": true}
	for _, c := range []struct {
		args, want []string
	}{
		{[]string{"start", "lab/vm.db"}, []string{"enable spawnah-lab-net-lan.service", "enable " + db, "start " + db}},
		{[]string{"start", "vm.manual", "web"}, []string{"start " + manual, "enable " + web, "start " + web}},
		{[]string{"restart", "manual", "container.job"}, []string{"restart " + manual, "restart " + job}},
		{[]string{"stop", "lab/web", "container.web", "old"}, []string{"stop " + web, "disable " + web,
			"stop spawnah-lab-vm-old.service", "disable spawnah-lab-vm-old.service"}},
	} {
		if code, out, calls := f.do(c.args...); code != exitOK || !slices.Equal(calls, c.want) {
			t.Errorf("%q: code %d, %q\n%s", c.args, code, calls, out)
		}
	}
	// A network that has failed is started for itself, or systemd would refuse
	// it, and the VM with it.
	const lan = "spawnah-lab-net-lan.service"
	sd.failed, sd.disabled = map[string]bool{lan: true}, nil
	if code, out, calls := f.do("start", "lab/db"); code != exitOK || !slices.Equal(calls, []string{"start " + lan, "enable " + db, "start " + db}) {
		t.Errorf("on a failed network: code %d, %q\n%s", code, calls, out)
	}
	sd.failOn = "start " + lan
	if code, out, calls := f.do("start", "lab/db"); code != exitError || len(calls) != 1 || !strings.Contains(out, "network.lan: systemd said no") {
		t.Errorf("on one that fails again: code %d, %q\n%s", code, calls, out)
	}
	sd.failed, sd.failOn = nil, ""
	sd.stopped = nil
	if code, out, calls := f.do("start", "manual"); code != exitOK || len(calls) != 0 {
		t.Errorf("start of a running manual VM: code %d, %q\n%s", code, calls, out)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"start", "old"}, "vm.old: its unit has no record of whether it starts at boot"},
		{[]string{"restart", "web", "old"}, "vm.old: its unit has no record of whether it starts at boot"},
		{[]string{"stop", "db"}, "name the one meant: ci/vm.db, lab/vm.db"},
		{[]string{"stop", "web", "only"}, "the names are of two projects, lab and ci"},
		{[]string{"stop", "nope"}, `no VM or container "nope" is installed`},
		{[]string{"stop", "lab/network.lan"}, `no VM or container "lab/network.lan" is installed`},
		{[]string{"stop", ""}, `no VM or container "" is installed`},
		{[]string{"stop"}, "stop takes the VMs and containers to stop"},
		{[]string{"down"}, "spawnah.toml"},
		{[]string{"down", "web"}, `unexpected argument "web"`},
		{[]string{"stop", "-f", "gone.toml", "web"}, "gone.toml"},
	} {
		if code, out, calls := f.do(c.args...); code != exitError || len(calls) != 0 || !strings.Contains(out, c.want) {
			t.Errorf("%q: code %d, %q\n%s", c.args, code, calls, out)
		}
	}

	// A spec that is there and wrong is an error, not a reason to look at the
	// host instead.
	if err := os.WriteFile("spawnah.toml", []byte("project = \"lab\"\nnonsense = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, calls := f.do("stop", "web"); code != exitError || len(calls) != 0 || !strings.Contains(out, "nonsense") {
		t.Errorf("broken spec: code %d, %q\n%s", code, calls, out)
	}
}

// A VM and a container left with one name are not taken for each other.
func TestInstalledBothKinds(t *testing.T) {
	f := noSpecFixture(t)
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=vm\nName=web\nHash=x\nSpec={}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-vm-web.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, calls := f.do("stop", "vm.web", "container.web"); code != exitError || len(calls) != 0 || !strings.Contains(out, "both as a VM and as a container") {
		t.Errorf("code %d, %q\n%s", code, calls, out)
	}
	if code, out, calls := f.do("stop", "container.web"); code != exitOK || len(calls) != 2 || calls[0] != "stop spawnah-lab-ct-web.service" {
		t.Errorf("code %d, %q\n%s", code, calls, out)
	}
}

func TestReadingWithoutSpec(t *testing.T) {
	f := noSpecFixture(t)
	f.env.root = false
	var journal []string
	f.env.journal = func(_ context.Context, args []string, _, _ io.Writer) (int, error) {
		journal = args
		return 0, nil
	}
	if code, out, _ := f.do("logs", "lab/db"); code != exitOK || !slices.Contains(journal, "--unit=spawnah-lab-vm-db.service") || strings.Contains(out, "log_console") {
		t.Errorf("logs: code %d, %q\n%s", code, journal, out)
	}
	if code, out, _ := f.do("logs", "manual"); code != exitOK || !strings.Contains(out, "manual's console is not kept in the journal") {
		t.Errorf("logs of a VM that keeps none: code %d\n%s", code, out)
	}

	code, out, _ := f.do("inspect", "vm.manual", "lab/db", "lan")
	var got []inspectInfo
	if code != exitOK || json.Unmarshal([]byte(out), &got) != nil || len(got) != 3 {
		t.Fatalf("inspect: code %d\n%s", code, out)
	}
	if got[0].ID != "vm.manual" || got[0].StartsAtBoot || got[1].Project != "lab" || !got[1].StartsAtBoot || got[1].MAC == "" ||
		got[2].ID != "network.lan" || got[2].Subnet != "10.50.0.0/24" {
		t.Errorf("inspect: %+v", got)
	}

	const show = "Id=spawnah-lab-vm-db.service\nControlGroup=/system.slice/x\nCPUUsageNSec=1\nMemoryCurrent=5\nMemoryMax=infinity\n"
	f.env.run = func(context.Context, string, ...string) ([]byte, error) { return []byte(show), nil }
	f.env.statsEvery = 1
	if code, out, _ := f.do("stats", "--json", "lab/vm.db"); code != exitOK || !strings.Contains(out, `"memory_limit_bytes": 3221225472`) {
		t.Errorf("stats: code %d\n%s", code, out)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"stats", "--no-stream"}, "name the spec file with -f FILE"},
		{[]string{"stats", "-l", "a=b", "web"}, "labels and environments need a spec"},
		{[]string{"inspect", "web", "nope"}, `no VM, container or network "nope" is installed`},
		{[]string{"inspect", "db"}, "name the one meant: ci/vm.db, lab/vm.db"},
	} {
		if code, out, _ := f.do(c.args...); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%q: code %d\n%s", c.args, code, out)
		}
	}
}

// ps, top, console and cp find what they are given where exec does.
func TestInsideWithoutSpec(t *testing.T) {
	f := noSpecFixture(t)
	var shown []string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "machinectl" && len(args) > 1 {
			shown = append(shown, args[1])
		}
		return nil, errors.New("not running")
	}
	for _, args := range [][]string{
		{"ps", "container.web"}, {"top", "lab/web"}, {"cp", "lab/container.web:/etc/hostname", "."}, {"cp", "a:b", "web:/tmp"},
	} {
		shown = nil
		if code, out, _ := f.do(args...); code != exitError || len(shown) == 0 || shown[0] != "lab-web" || !strings.Contains(out, "lab-web is not running") {
			t.Errorf("%q: code %d, %q\n%s", args, code, shown, out)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"cp", "web:/a", "ci/only:/b"}, "not between two"},
		{[]string{"cp", "/a", "/b"}, "cp needs a container's path on one side"},
		{[]string{"cp", "nope:/a", "/b"}, `no VM or container "nope" is installed`},
		{[]string{"cp", "/a", "manual:/b"}, "cp into or out of VM manual is not supported yet"},
		{[]string{"exec", "--console", "web"}, "a container has no console"},
		{[]string{"exec", "--console", "nope"}, `no VM or container "nope" is installed`},
		{[]string{"top", "db"}, "name the one meant"},
	} {
		if code, out, _ := f.do(c.args...); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%q: code %d\n%s", c.args, code, out)
		}
	}
}

// With a spec too, a command takes the names spawnah ps shows.
func TestPsNamesWithSpec(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.install()
	for _, name := range []string{"web", "vm.web", "lab/web", "lab/vm.web"} {
		if code, out, calls := f.do("stop", "-f", f.specPath, name); code != exitOK || len(calls) != 2 {
			t.Errorf("%s: code %d, %q\n%s", name, code, calls, out)
		}
	}
	if code, out, calls := f.do("stop", "-f", f.specPath, "other/web"); code != exitError || len(calls) != 0 || !strings.Contains(out, "in the spec") {
		t.Errorf("another project's: code %d, %q\n%s", code, calls, out)
	}
}
