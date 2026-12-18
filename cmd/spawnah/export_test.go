// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
)

const exportSpec = `
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[network.back]
subnet = "10.60.0.0/24"
mode = "isolated"

[vm.web]
image = "quay.io/fedora/fedora-bootc:45"
networks = ["lan"]
labels = { role = "web" }

[container.db]
image = "docker.io/library/postgres:17"
command = ["postgres"]
networks = ["back"]
ip = "10.60.0.30"
`

func exportRun(f *fixture, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	e := f.env
	e.stdout, e.stderr = &stdout, &stderr
	code := run(e, append([]string{"export", "-f", f.specPath}, args...))
	return code, stdout.String(), stderr.String()
}

func TestExport(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(exportSpec)
	lan, back := resource.BridgeName("lab", "lan"), resource.BridgeName("lab", "back")

	code, out, errs := exportRun(f)
	if code != exitOK {
		t.Fatalf("code %d\n%s", code, errs)
	}
	for _, want := range []string{
		"# /etc/systemd/network/10-" + lan + ".netdev\n", "# /etc/systemd/network/10-" + back + ".network\n",
		"# /etc/systemd/system/vmspawn-lab-web.service\n", "# /etc/systemd/nspawn/lab-db.nspawn\n",
		"# /etc/systemd/system/systemd-nspawn@lab-db.service.d/spawnah.conf\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(errs, "warning: network.back: mode: guests can still reach the host") {
		t.Errorf("warnings:\n%s", errs)
	}

	// A name, or a label, picks out a VM and the networks it is on.
	for _, args := range [][]string{{"web"}, {"vm.web"}, {"-l", "role=web"}} {
		code, out, errs = exportRun(f, args...)
		if code != exitOK || !strings.Contains(out, "vmspawn-lab-web.service") || !strings.Contains(out, lan+".netdev") ||
			strings.Contains(out, "lab-db") || strings.Contains(out, back) {
			t.Errorf("export %v: code %d\n%s%s", args, code, out, errs)
		}
	}
	if code, _, errs := exportRun(f, "nope"); code != exitError || !strings.Contains(errs, `no VM, container or network "nope"`) {
		t.Errorf("an unknown name: code %d\n%s", code, errs)
	}
	if code, _, errs := exportRun(f, "-l", "role=db"); code != exitError || !strings.Contains(errs, "no VM or container of the spec has those labels") {
		t.Errorf("a label nothing has: code %d\n%s", code, errs)
	}
}

func TestExportDir(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(exportSpec)
	dir := filepath.Join(f.dir, "out")
	if code, out, errs := exportRun(f, "-o", dir, "db"); code != exitOK || out != "" {
		t.Fatalf("code %d\n%s%s", code, out, errs)
	}
	data, err := os.ReadFile(filepath.Join(dir, "etc/systemd/nspawn/lab-db.nspawn"))
	if err != nil || !strings.Contains(string(data), "Parameters=postgres\n") {
		t.Errorf("the .nspawn file: %v\n%s", err, data)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc/systemd/system/systemd-nspawn@lab-db.service.d/spawnah.conf")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc/systemd/system/vmspawn-lab-web.service")); err == nil {
		t.Error("wrote a VM that was not named")
	}

	// Nothing is written over, and nothing is written when one would be.
	if code, _, errs := exportRun(f, "-o", dir); code != exitError || !strings.Contains(errs, "is there already") {
		t.Errorf("into a directory with the files: code %d\n%s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc/systemd/system/vmspawn-lab-web.service")); err == nil {
		t.Error("wrote some files before refusing")
	}
	if _, _, errs := exportRun(f, "-o", dir); !strings.Contains(errs, "warning: network.back: ") {
		t.Errorf("no warnings with the refusal:\n%s", errs)
	}
}
