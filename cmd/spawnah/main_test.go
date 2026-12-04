package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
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
		env: env{stdout: out, stderr: out, unitDir: filepath.Join(dir, "system")},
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

// install writes the units the current spec renders to, as `up` would.
func (f *fixture) install() {
	f.t.Helper()
	c, err := config.Load(f.specPath)
	if err != nil {
		f.t.Fatal(err)
	}
	o := unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir, NetworkdDir: filepath.Join(f.dir, "network")}
	for _, r := range resource.FromConfig(c) {
		for _, file := range unit.Files(r, o) {
			if err := os.MkdirAll(filepath.Dir(file.Path), 0o755); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
				f.t.Fatal(err)
			}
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
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "~ vm.web") || !strings.Contains(out, "1 to update") {
		t.Fatalf("memory change: code %d\n%s", code, out)
	}

	f.writeSpec(strings.Replace(spec, `memory = "4G"`, `disk = "40G"`, 1))
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "-/+ vm.web") {
		t.Fatalf("disk change: code %d\n%s", code, out)
	}

	f.writeSpec("project = \"lab\"\n")
	code, out = f.plan()
	if code != exitChanges || !strings.Contains(out, "2 to delete") {
		t.Fatalf("emptied spec: code %d\n%s", code, out)
	}
	if strings.Index(out, "vm.web") > strings.Index(out, "network.lan") {
		t.Errorf("vm must be deleted before its network:\n%s", out)
	}
}

func TestPlanIgnoresOtherProjects(t *testing.T) {
	f := newFixture(t)
	f.install()
	// "lab-b" units match the glob for "lab" but belong to another project.
	f.writeSpec(strings.Replace(spec, `project = "lab"`, `project = "lab-b"`, 1))
	f.install()

	f.writeSpec("project = \"lab\"\n")
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "Plan: 2 to delete.") {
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
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "not created by spawnah") {
		t.Errorf("foreign unit: code %d\n%s", code, out)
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
		{[]string{"plan", "extra"}, exitError, "unexpected argument"},
	}
	for _, c := range cases {
		f.out.Reset()
		if code := run(f.env, c.args); code != c.code || !strings.Contains(f.out.String(), c.want) {
			t.Errorf("%v: code %d, output %q", c.args, code, f.out.String())
		}
	}
}
