// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
)

func TestStartStop(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.dataRoot = t.TempDir()
	vms := "project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.db]\nimage = \"y\"\nnetworks = [\"lan\"]\n[vm.manual]\nimage = \"y\"\nautostart = false\n"
	f.writeSpec(vms)
	f.install()
	// A container's unit is rendered from its unpacked image: one by hand.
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

	// What up made for them to start from.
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

	// Only what is named, and nothing twice.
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

	// Named in the spec, and not made yet.
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n[vm.new]\nimage = \"y\"\n")
	if code, calls := call("start", "db", "new"); code != exitError || len(calls) != 0 || !strings.Contains(f.out.String(), "new has not been made on this host") {
		t.Errorf("not made: code %d, %q\n%s", code, calls, f.out)
	}

	f.env.root = false
	if code, _ := call("stop", "db"); code != exitError || !strings.Contains(f.out.String(), "stop must be run as root") {
		t.Errorf("not root: code %d\n%s", code, f.out)
	}
}
