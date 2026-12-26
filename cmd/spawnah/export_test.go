// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"maps"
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
		"# /etc/systemd/system/vmspawn-lab-web.service\n", "# /etc/systemd/nspawn/lab-db.nspawn.in\n",
		"# /etc/systemd/system/systemd-nspawn@lab-db.service.d/spawnah.conf\n",
		"# /etc/systemd/system/multi-user.target.wants/vmspawn-lab-web.service\n" +
			"# A link, which enables the unit: ln -s /etc/systemd/system/vmspawn-lab-web.service /etc/systemd/system/multi-user.target.wants/vmspawn-lab-web.service\n",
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
	if code, _, errs := exportRun(f, "--arch", "x86"); code != exitError || !strings.Contains(errs, `--arch "x86"`) {
		t.Errorf("--arch: code %d\n%s", code, errs)
	}
	if code, _, errs := exportRun(f, "nope"); code != exitError || !strings.Contains(errs, `no VM, container or network "nope"`) {
		t.Errorf("an unknown name: code %d\n%s", code, errs)
	}
	if code, _, errs := exportRun(f, "-l", "role=db"); code != exitError || !strings.Contains(errs, "no VM or container of the spec has those labels") {
		t.Errorf("a label nothing has: code %d\n%s", code, errs)
	}
}

func TestExportInContainer(t *testing.T) {
	const spec = `project = "lab"
[container.a]
image = "localhost/a:1"
binds = ["data:/data"]
[container.b]
image = "localhost/b:1"
binds = ["~/b:/b"]
[container.c]
image = "localhost/c:1"
binds = ["/srv/c:/c"]
`
	f := newFixture(t)
	f.writeSpec(spec)
	if code, out, errs := exportRun(f, "a"); code != exitOK || !strings.Contains(out, "Bind="+f.dir+"/data:/data") || !strings.Contains(errs, "warning: container.a: host: data is ") {
		t.Errorf("outside one: code %d\n%s%s", code, out, errs)
	}
	for _, marker := range []string{"run/.containerenv", ".dockerenv"} {
		path := filepath.Join(f.env.dataRoot, marker)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			args []string
			code int
			want string
		}{
			{[]string{"a"}, exitError, "container.a: data\nhint: give --base-dir DIR"},
			{[]string{"b"}, exitError, "container.b: ~/b\nhint: write those with ~"},
			{[]string{"--base-dir", "/etc/lab", "b"}, exitError, "container.b: ~/b\n"},
			{[]string{"--base-dir", "etc", "a"}, exitError, `--base-dir "etc"`},
			{[]string{"c"}, exitOK, ""},
			{[]string{"--base-dir", "/etc/lab", "a"}, exitOK, ""},
		} {
			code, out, errs := exportRun(f, tc.args...)
			if code != tc.code || !strings.Contains(errs, tc.want) || code != exitOK && out != "" {
				t.Errorf("%s: %v: code %d\n%s%s", marker, tc.args, code, out, errs)
			}
			if len(tc.args) == 3 && code == exitOK && (!strings.Contains(out, "Bind=/etc/lab/data:/data") || strings.Contains(errs, "host: data")) {
				t.Errorf("--base-dir:\n%s%s", out, errs)
			}
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExportDir(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(exportSpec)
	dir := filepath.Join(f.dir, "out")
	if code, out, errs := exportRun(f, "-o", dir, "db"); code != exitOK || out != "" {
		t.Fatalf("code %d\n%s%s", code, out, errs)
	}
	data, err := os.ReadFile(filepath.Join(dir, "etc/systemd/nspawn/lab-db.nspawn.in"))
	if err != nil || !strings.Contains(string(data), "Volatile=overlay\n") {
		t.Errorf("the .nspawn file: %v\n%s", err, data)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc/systemd/system/systemd-nspawn@lab-db.service.d/spawnah.conf")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc/systemd/system/vmspawn-lab-web.service")); err == nil {
		t.Error("wrote a VM that was not named")
	}

	// Nothing is written over, a link or an older export's file either, and
	// nothing is written when one would be.
	const (
		web  = "etc/systemd/system/vmspawn-lab-web.service"
		link = "etc/systemd/system/multi-user.target.wants/vmspawn-lab-web.service"
	)
	refused := func(dir, path string) {
		t.Helper()
		before := tree(t, dir)
		code, _, errs := exportRun(f, "-o", dir)
		if code != exitError || !strings.Contains(errs, filepath.Join(dir, path)+" is there already\n") || !strings.Contains(errs, "warning: network.back: ") {
			t.Errorf("over %s: code %d\n%s", path, code, errs)
		}
		if after := tree(t, dir); !maps.Equal(before, after) {
			t.Errorf("refused, and changed the files all the same:\n%v\n%v", before, after)
		}
	}
	refused(dir, "etc/systemd/network/10-"+resource.BridgeName("lab", "back")+".netdev")
	for _, path := range []string{web, link} {
		dir := t.TempDir()
		at := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if path == link {
			err = os.Symlink("/dev/null", at)
		} else {
			err = os.WriteFile(at, []byte("# Exported by spawnah from vm web of project lab.\n[Service]\n"), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		refused(dir, path)
	}

	// An empty directory is as good as a new one.
	empty := t.TempDir()
	if code, _, errs := exportRun(f, "-o", empty); code != exitOK || tree(t, empty)[link] != "/"+web {
		t.Errorf("into an empty directory: code %d\n%s", code, errs)
	}

	// The flag that once wrote over an export says what to do in its place.
	for _, args := range [][]string{{"-o", dir, "--replace"}, {"-replace=true", "-o", dir}, {"-o", dir, "web", "--replace"}} {
		if code, out, errs := exportRun(f, args...); code != exitError || out != "" || !strings.HasPrefix(errs, "spawnah: export: --replace is gone: ") {
			t.Errorf("%v: code %d\n%s%s", args, code, out, errs)
		}
	}
}

// tree is what each file under dir holds, or the target of a link.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if d.Type()&os.ModeSymlink != 0 {
			out[rel], err = os.Readlink(path)
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // in the test's directory
		out[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
