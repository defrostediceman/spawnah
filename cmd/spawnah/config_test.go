// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// Two VMs written out, & the same two made from a template.
const (
	twoWritten = `
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[vm.web1]
image = "quay.io/fedora/fedora-bootc:45"
memory = "4G"
networks = ["lan"]
ip = "10.50.0.11"
labels = { role = "web", name = "web1" }

[vm.web2]
image = "quay.io/fedora/fedora-bootc:45"
memory = "2G"
networks = ["lan"]
ip = "10.50.0.12"
labels = { role = "web", name = "web2" }
`
	twoTemplated = `
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[vm_template.web]
image = "quay.io/fedora/fedora-bootc:45"
memory = "4G"
networks = ["lan"]
labels = { role = "web", name = "{name}" }

[vm.web1]
template = "web"
ip = "10.50.0.11"

[vm.web2]
template = "web"
ip = "10.50.0.12"
memory = "2G"
`
)

func TestTemplateChangesNothingOnTheHost(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(twoWritten)
	f.install()
	f.writeSpec(twoTemplated)
	if code, out := f.plan(); code != exitOK || !strings.Contains(out, "No changes") {
		t.Fatalf("moving the VMs onto a template: code %d\n%s", code, out)
	}
	// & the other way, by changing the template.
	f.writeSpec(strings.Replace(twoTemplated, `memory = "4G"`, `memory = "8G"`, 1))
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "~ vm.web1  update: memory (") || strings.Contains(out, "vm.web2") {
		t.Errorf("a change to the template: code %d\n%s", code, out)
	}
}

func TestConfig(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(twoTemplated)
	f.out.Reset()
	if code := run(f.env, []string{"config", "-f", f.specPath}); code != exitOK {
		t.Fatalf("code %d\n%s", code, f.out)
	}
	out := f.out.String()
	for _, want := range []string{"[vm.web1]", `name = "web1"`, `name = "web2"`, `memory = "2G"`} {
		if !strings.Contains(out, want) {
			t.Errorf("config does not show %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "template") || strings.Contains(out, "{name}") {
		t.Errorf("config left the template in:\n%s", out)
	}

	// What config prints is a spec giving the same host.
	f.writeSpec(out)
	f.install()
	f.writeSpec(twoTemplated)
	if code, plan := f.plan(); code != exitOK {
		t.Errorf("config's spec and the spec differ on the host: code %d\n%s", code, plan)
	}

	f.writeSpec(twoTemplated + "\n[vm.web3]\ntemplate = \"nope\"\n")
	f.out.Reset()
	if code := run(f.env, []string{"config", "-f", f.specPath}); code != exitError || !strings.Contains(f.out.String(), "there is no vm_template.nope") {
		t.Errorf("a spec with a mistake: code %d\n%s", code, f.out)
	}
	f.out.Reset()
	if code := run(f.env, []string{"config", "-f", f.specPath, "extra"}); code != exitError {
		t.Errorf("an extra argument: code %d", code)
	}
}
