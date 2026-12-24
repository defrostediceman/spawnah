// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/export"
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

func TestExportReplace(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(exportSpec)
	dir := filepath.Join(f.dir, "a [host]")
	ok := func(args ...string) string {
		t.Helper()
		code, _, errs := exportRun(f, append([]string{"-o", dir, "--replace"}, args...)...)
		if code != exitOK {
			t.Fatalf("%v: code %d\n%s", args, code, errs)
		}
		return errs
	}
	refused := func(want string) {
		t.Helper()
		before := tree(t, dir)
		if code, _, errs := exportRun(f, "-o", dir, "--replace"); code != exitError || !strings.Contains(errs, want) {
			t.Errorf("code %d, want %q:\n%s", code, want, errs)
		}
		if after := tree(t, dir); !maps.Equal(before, after) {
			t.Errorf("refused, and changed the files all the same:\n%v\n%v", before, after)
		}
	}
	at := func(path string) string { return filepath.Join(dir, path) }
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(at(path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at(path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const (
		web    = "etc/systemd/system/vmspawn-lab-web.service"
		db     = "etc/systemd/nspawn/lab-db.nspawn.in"
		dropIn = "etc/systemd/system/systemd-nspawn@lab-db.service.d/spawnah.conf"
	)

	if code, _, errs := exportRun(f, "--replace"); code != exitError || !strings.Contains(errs, "needs -o") {
		t.Errorf("--replace alone: code %d\n%s", code, errs)
	}
	if errs := ok(); !strings.Contains(errs, "wrote "+at(web)) || !strings.Contains(errs, "systemctl daemon-reload") {
		t.Errorf("the first export:\n%s", errs)
	}
	first := tree(t, dir)
	if errs := ok(); strings.Contains(errs, "wrote ") || strings.Contains(errs, "daemon-reload") || !strings.Contains(errs, "unchanged "+at(web)) {
		t.Errorf("the same again:\n%s", errs)
	}

	// Files that are nobody's, another project's, another spec's or a copy.
	others := map[string]string{
		"etc/systemd/system/vmspawn-other.service":                   "[Service]\n",
		"etc/systemd/system/vmspawn-lab-web-copy.service":            first[web],
		"var/lib/machines/lab-db/etc/lab":                            "root",
		"var/lib/vmspawn/lab-web/disk.raw":                           "disk",
		"etc/systemd/system/systemd-nspawn@lab-db.service.d/my.conf": "[Service]\n",
	}
	for path, content := range others {
		write(path, content)
	}
	spec := f.specPath
	f.specPath = filepath.Join(f.dir, "dev.toml")
	f.writeSpec(strings.Replace(exportSpec, `"lab"`, `"dev"`, 1))
	if errs := ok(); strings.Contains(errs, "removed ") {
		t.Errorf("exporting another project:\n%s", errs)
	}
	f.specPath = spec

	// Only the whole project says what is no longer in the spec.
	noDB, _, _ := strings.Cut(exportSpec, "[container.db]")
	f.writeSpec(strings.Replace(noDB, "labels", "cpus = 2\nlabels", 1))
	if errs := ok("web"); !strings.Contains(errs, "wrote "+at(web)) || strings.Contains(errs, "removed ") {
		t.Errorf("one VM:\n%s", errs)
	}
	// The settings its last start made go too.
	made := "run/systemd/nspawn/lab-db.nspawn"
	write(made, "# Exported from container db of project lab.\n# Made from /etc/systemd/nspawn/lab-db.nspawn.in, the image and the spec, at each start: a change here goes at the next.\n[Exec]\n")
	errs := ok()
	for _, p := range []string{db, dropIn, "etc/systemd/system/prepare-nspawn-lab-db.service", made} {
		if !strings.Contains(errs, "removed "+at(p)+"\n") {
			t.Errorf("%s is not said to be removed:\n%s", p, errs)
		}
		if _, err := os.Lstat(at(p)); err == nil {
			t.Errorf("%s is still there", p)
		}
	}
	now := tree(t, dir)
	for path, content := range others {
		if now[path] != content {
			t.Errorf("%s was changed", path)
		}
	}
	if now["etc/systemd/nspawn/dev-db.nspawn.in"] == "" {
		t.Error("removed another project's")
	}
	for path := range now {
		if strings.HasSuffix(path, ".tmp") {
			t.Errorf("left %s", path)
		}
	}

	// A file that is no longer what spawnah wrote for this project.
	f.writeSpec(exportSpec)
	f2 := now["etc/systemd/system/vmspawn-dev-web.service"]
	sealed := strings.SplitAfterN(now[web], "\n", 3)
	for _, tc := range []struct{ content, want string }{
		{now[web] + "Nice=5\n", "vmspawn-lab-web.service was edited since"},
		{sealed[0] + sealed[2], "vmspawn-lab-web.service has no checksum"},
		{f2, "vmspawn-lab-web.service is project dev's"},
		{"[Service]\n", "vmspawn-lab-web.service was not written by spawnah export"},
	} {
		write(web, tc.content)
		refused(tc.want)
	}
	if err := os.Remove(at(web)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", at(web)); err != nil {
		t.Fatal(err)
	}
	refused("vmspawn-lab-web.service was not written by spawnah export")
	_ = os.Remove(at(web))
	ok()

	// Links go where they are not wanted, and one to elsewhere is not touched.
	const (
		webLink = "etc/systemd/system/multi-user.target.wants/vmspawn-lab-web.service"
		dbLink  = "etc/systemd/system/multi-user.target.wants/systemd-nspawn@lab-db.service"
		preset  = "etc/systemd/system-preset/50-vmspawn-lab-web.preset"
	)
	now = tree(t, dir)
	if now[webLink] != "/"+web || now[dbLink] != "/usr/lib/systemd/system/systemd-nspawn@.service" || now[preset] == "" {
		t.Errorf("the links: %q, %q", now[webLink], now[dbLink])
	}
	f.writeSpec(strings.ReplaceAll(exportSpec, "networks = [", "autostart = false\nnetworks = ["))
	ok()
	now = tree(t, dir)
	for _, p := range []string{webLink, dbLink, preset, strings.Replace(preset, "vmspawn-lab-web", "nspawn-lab-db", 1)} {
		if _, there := now[p]; there {
			t.Errorf("autostart is off, and there is %s", p)
		}
	}
	f.writeSpec(exportSpec)
	if err := os.Symlink("/dev/null", at(webLink)); err != nil {
		t.Fatal(err)
	}
	refused("vmspawn-lab-web.service is a link to /dev/null")
	_ = os.Remove(at(webLink))
	ok()

	// An older export's .nspawn file, which nspawn would read in place of
	// the one a start makes, goes even when the container alone is exported.
	older := "etc/systemd/nspawn/lab-db.nspawn"
	write(older, tree(t, dir)[db])
	if errs := ok("db"); !strings.Contains(errs, "removed "+at(older)+"\n") || !strings.Contains(errs, "note: a root that an older export made") {
		t.Errorf("an older export's .nspawn file:\n%s", errs)
	}
	if _, err := os.Lstat(at(older)); err == nil {
		t.Error("an older export's .nspawn file is still there")
	}
	write(older, "[Exec]\nBoot=no\n")
	refused("lab-db.nspawn was not written by spawnah export, and nspawn would read it in place of the settings made at each start")
	_ = os.Remove(at(older))
	ok()

	// Links whose units were removed by hand, of guests the spec does not
	// have: a VM's can only be export's, a container's may be anybody's.
	const (
		goneVM = "etc/systemd/system/multi-user.target.wants/vmspawn-lab-old.service"
		goneCT = "etc/systemd/system/multi-user.target.wants/systemd-nspawn@lab-old.service"
		other  = "etc/systemd/system/multi-user.target.wants/vmspawn-dev-old.service"
	)
	for path, target := range map[string]string{
		goneVM: "/etc/systemd/system/vmspawn-lab-old.service",
		goneCT: "/usr/lib/systemd/system/systemd-nspawn@.service",
		other:  "/etc/systemd/system/vmspawn-dev-old.service",
	} {
		if err := os.Symlink(target, at(path)); err != nil {
			t.Fatal(err)
		}
	}
	errs = ok()
	now = tree(t, dir)
	if !strings.Contains(errs, "removed "+at(goneVM)+"\n") || now[goneVM] != "" {
		t.Errorf("a VM's dangling link:\n%s", errs)
	}
	if !strings.Contains(errs, "left "+at(goneCT)+": ") || now[goneCT] == "" {
		t.Errorf("a container's link with nothing to it:\n%s", errs)
	}
	if now[other] == "" {
		t.Error("removed another project's link")
	}
	_ = os.Remove(at(goneCT))

	// With any file of export's left for the guest, it is export's.
	if err := os.Remove(at(dropIn)); err != nil {
		t.Fatal(err)
	}
	f.writeSpec(noDB)
	if errs := ok(); !strings.Contains(errs, "removed "+at(dbLink)+"\n") || tree(t, dir)[dbLink] != "" {
		t.Errorf("a container with no drop-in:\n%s", errs)
	}
	f.writeSpec(exportSpec)
	ok()

	// One edited and no longer in the spec is left, and said to be.
	edited := tree(t, dir)[db] + "# mine\n"
	write(db, edited)
	f.writeSpec(noDB)
	if errs := ok(); !strings.Contains(errs, "left "+at(db)) || tree(t, dir)[db] != edited {
		t.Errorf("an edited file of what is gone:\n%s", errs)
	}
	f.writeSpec("project = \"lab\"\n")
	refused("the spec defines nothing")
}

// TestExportOldHeader: files an older export wrote, with the tool's name in
// their header, are export's still: written over when they differ, removed
// when the spec no longer has them, and refused once edited.
func TestExportOldHeader(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(exportSpec)
	dir := filepath.Join(f.dir, "host")
	ok := func(args ...string) string {
		t.Helper()
		code, _, errs := exportRun(f, append([]string{"-o", dir, "--replace"}, args...)...)
		if code != exitOK {
			t.Fatalf("%v: code %d\n%s", args, code, errs)
		}
		return errs
	}
	ok()
	exported := tree(t, dir)
	// As the older export sealed them.
	old := map[string]string{}
	for path, content := range exported {
		first, rest, _ := strings.Cut(content, "\n")
		name, isFile := strings.CutPrefix(first, "# Exported from ")
		if !isFile {
			continue
		}
		_, rest, _ = strings.Cut(rest, "\n")
		header := "# Exported by spawnah from " + name + "\n"
		sum := sha256.Sum256([]byte(header + rest))
		old[path] = header + "# Checksum: sha256:" + hex.EncodeToString(sum[:]) + "\n" + rest
		if err := os.WriteFile(filepath.Join(dir, path), []byte(old[path]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if len(old) == 0 {
		t.Fatal("no exported file")
	}

	errs := ok()
	if strings.Contains(errs, "left ") || strings.Contains(errs, "removed ") {
		t.Errorf("the old files:\n%s", errs)
	}
	for path := range old {
		if !strings.Contains(errs, "wrote "+filepath.Join(dir, path)+"\n") {
			t.Errorf("%s was not written again:\n%s", path, errs)
		}
	}
	if now := tree(t, dir); !maps.Equal(now, exported) {
		t.Errorf("not as a new export writes them:\n%v\n%v", now, exported)
	}

	const db = "etc/systemd/nspawn/lab-db.nspawn.in"
	for path, content := range old {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	noDB, _, _ := strings.Cut(exportSpec, "[container.db]")
	f.writeSpec(noDB)
	if errs := ok(); !strings.Contains(errs, "removed "+filepath.Join(dir, db)+"\n") {
		t.Errorf("an old file the spec no longer has:\n%s", errs)
	}

	f.writeSpec(exportSpec)
	const web = "etc/systemd/system/vmspawn-lab-web.service"
	if err := os.WriteFile(filepath.Join(dir, web), []byte(old[web]+"Nice=5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := exportRun(f, "-o", dir, "--replace"); code != exitError || !strings.Contains(errs, "vmspawn-lab-web.service was edited since") {
		t.Errorf("an edited old file: code %d\n%s", code, errs)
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

// Settings in /run have no checksum: only those the start script made, which
// name the file they were made from, are removed with it.
func TestMadeAtStart(t *testing.T) {
	const in = "etc/systemd/nspawn/lab-db.nspawn.in"
	for content, want := range map[string]bool{
		"# Exported from container db of project lab.\n# Made from /etc/systemd/nspawn/lab-db.nspawn.in, the image and the spec, at each start: a change here goes at the next.\n[Exec]\n": true,
		"# Exported by spawnah from container db of project lab.\n# Made from /etc/systemd/nspawn/lab-db.nspawn.in, the image and the spec, at each start.\n":                              true,
		"# Exported from container db of project lab.\n[Exec]\nBoot=yes\n":                                                                                                                 false,
		"# Exported from container db of project lab.\n# Made from /etc/systemd/nspawn/other-db.nspawn.in, the image.\n":                                                                   false,
		"# Exported from container db of project lab.\n# Made from me, by hand.\n# lab-db.nspawn.in, not this\n":                                                                           false,
		"# Exported from container db of project lab.\n":                                                                                                                                   false,
	} {
		if got := madeAtStart(content, in); got != want {
			t.Errorf("madeAtStart(%q) = %v", content, got)
		}
	}
}

// A file with the new header and no checksum was never written by export:
// it is not said to be 0.15.0's.
func TestNotOursNoChecksum(t *testing.T) {
	for content, want := range map[string]string{
		"# Exported by spawnah from vm web of project lab.\n[Service]\n": "0.15.0",
		"# Exported from vm web of project lab.\n[Service]\n":            "not written by export",
	} {
		o, ok := export.ReadOrigin(content)
		if got := notOurs(o, ok, "lab"); !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q in it", content, got, want)
		}
	}
}
