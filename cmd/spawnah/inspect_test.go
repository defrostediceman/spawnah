// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// All spawnah knows of what is named, as a JSON list, or each through a
// template over the JSON's names.
func TestInspect(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.env.cacheDir = "/cache/images"
	sd := f.env.systemd.(*fakeState)
	sd.disabled = map[string]bool{"spawnah-lab-vm-web.service": true}
	inspect := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, append([]string{"inspect", "-f", f.specPath}, args...)), f.out.String()
	}

	code, out := inspect("web", "lan")
	var got []map[string]any
	if code != exitOK || json.Unmarshal([]byte(out), &got) != nil || len(got) != 2 {
		t.Fatalf("code %d\n%s", code, out)
	}
	vm, net := got[0], got[1]
	if vm["id"] != "vm.web" || vm["kind"] != "vm" || vm["machine"] != "lab-web" || vm["state"] != "active" ||
		vm["starts_at_boot"] != false || vm["unit"] != "spawnah-lab-vm-web.service" ||
		!strings.HasSuffix(vm["disk"].(string), "/lab/vms/web/disk.raw") {
		t.Errorf("vm: %v", vm)
	}
	if spec, ok := vm["spec"].(map[string]any); !ok || spec["image"] != "quay.io/fedora/fedora-bootc:45" || spec["memory"] != float64(4<<30) {
		t.Errorf("vm spec: %v", vm["spec"])
	}
	cards, _ := vm["cards"].([]any)
	if len(cards) != 1 {
		t.Fatalf("vm cards: %v", vm["cards"])
	}
	if card := cards[0].(map[string]any); card["network"] != "lan" || card["tap"] != "vt-lab-web" ||
		!strings.HasPrefix(card["bridge"].(string), "sp-") || card["mac"] == "" {
		t.Errorf("vm card: %v", card)
	}
	if c, ok := net["cards"].([]any); !ok || len(c) != 0 {
		t.Errorf("network cards: %v", net["cards"])
	}
	if net["id"] != "network.lan" || net["subnet"] != "10.50.0.0/24" || net["machine"] != "" || net["notes"] == nil {
		t.Errorf("network: %v", net)
	}

	// Numbers as written; one that is not set, as podman's templates show it.
	if code, out := inspect("--format", "{{.state}} {{.spec.memory}} {{.spec.nope}}", "web"); code != exitOK || out != "active 4294967296 <no value>\n" {
		t.Errorf("format: code %d\n%q", code, out)
	}

	// A container's unpacked image; a unit of an older spawnah's with no
	// spec recorded; and one the spec no longer has, found by its ID.
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=app\nHash=x\nBase=t1\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-app.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	unit = "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=vm\nName=lan\nHash=x\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-vm-lan.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := inspect("--format", "{{.id}} {{.root}} {{.spec.image}}", "app", "vm.lan", "network.lan"); code != exitOK ||
		out != "container.app "+f.env.dataRoot+"/cache/images/trees/t1/rootfs <no value>\nvm.lan  <no value>\nnetwork.lan  <no value>\n" {
		t.Errorf("by ID and gone from the spec: code %d\n%q", code, out)
	}

	f.writeSpec(spec + "[vm.later]\nimage = \"y\"\n")
	code, out = inspect("--format", "{{.id}}", "nope", "web")
	if code != exitError || !strings.Contains(out, "vm.web\n") || !strings.Contains(out, `no VM, container or network "nope" here or in the spec`) ||
		!strings.Contains(out, "its networks: lan") || !strings.Contains(out, "inspect found nothing for nope") {
		t.Errorf("one unknown: code %d\n%s", code, out)
	}
	f.writeSpec(spec + "[vm.later]\nimage = \"y\"\n")
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "inspect takes the VMs, containers or networks to show"},
		{[]string{"nope"}, `no VM, container or network "nope" here or in the spec`},
		{[]string{"later"}, "later has not been made on this host"},
		{[]string{"--format", "{{.state", "web"}, "--format: template"},
		{[]string{"--format", "{{.state.x}}", "web"}, "the names are the JSON's"},
	} {
		if code, out := inspect(c.args...); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%v: code %d\n%s", c.args, code, out)
		}
	}
}
