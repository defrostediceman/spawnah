// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// All spawnah knows of what is named, as a JSON list, or each through a
// template over the JSON's names.
func TestInspect(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.env.cacheDir = "/cache"
	sd := f.env.systemd.(*fakeState)
	sd.disabled = map[string]bool{"spawnah-lab-vm-web.service": true}
	inspect := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, append([]string{"inspect", "-f", f.specPath}, args...)), f.out.String()
	}

	// Not as root.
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
	if net["id"] != "network.lan" || net["subnet"] != "10.50.0.0/24" || net["machine"] != "" || net["notes"] == nil {
		t.Errorf("network: %v", net)
	}

	// Numbers as written; one that is not set, as podman's templates show it.
	if code, out := inspect("--format", "{{.state}} {{.spec.memory}} {{.spec.nope}}", "web"); code != exitOK || out != "active 4294967296 <no value>\n" {
		t.Errorf("format: code %d\n%q", code, out)
	}

	f.writeSpec(spec + "[vm.later]\nimage = \"y\"\n")
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "inspect takes the VMs, containers or networks to show"},
		{[]string{"nope"}, `no VM, container or network "nope" in the spec`},
		{[]string{"later"}, "later has not been made on this host"},
		{[]string{"--format", "{{.state", "web"}, "--format: template"},
		{[]string{"--format", "{{.state.x}}", "web"}, "the names are the JSON's"},
	} {
		if code, out := inspect(c.args...); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%v: code %d\n%s", c.args, code, out)
		}
	}
}
