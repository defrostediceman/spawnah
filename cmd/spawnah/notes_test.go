// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/internal/resource"
)

func (f *fixture) writeTrouble(vm string, tr trouble) {
	f.t.Helper()
	path := filepath.Join(f.env.dataRoot, resource.TroubleFile("lab", vm))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := tr.write(path); err != nil {
		f.t.Fatal(err)
	}
}

// The host-wide status says of a VM what the one of its spec does, with the
// project before its name.
func TestHostStatusNotes(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(spec + `ephemeral = true
healthy_status = "ready"
[vm.web.inject.credential_commands]
"app.key" = ["/usr/local/bin/ok"]
"b.killed" = ["/usr/local/bin/slow"]
"runner.token" = ["/usr/local/bin/mint-token", "--repo", "a"]
"z.never" = ["/usr/local/bin/x"]
`)
	f.install()
	t.Chdir(t.TempDir())
	st := f.env.systemd.(*fakeState)
	const web = "spawnah-lab-vm-web.service"
	notes := func(args ...string) []string {
		t.Helper()
		code, out, _ := f.do(append([]string{"status", "--json"}, args...)...)
		var got struct{ Resources []statusRow }
		if code != exitOK || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatalf("code %d\n%s", code, out)
		}
		i := slices.IndexFunc(got.Resources, func(r statusRow) bool { return r.ID == "vm.web" })
		return got.Resources[i].Notes
	}
	both := func(want ...string) {
		t.Helper()
		host, one := notes(), notes("-f", f.specPath)
		if len(host) != len(want) || len(one) != len(want) {
			t.Fatalf("host-wide: %q\nof the spec: %q", host, one)
		}
		for i, w := range want {
			if host[i] != "lab/"+one[i] || !strings.Contains(one[i], w) {
				t.Errorf("not %q:\nhost-wide: %q\nof the spec: %q", w, host[i], one[i])
			}
		}
	}

	both()
	st.failed = map[string]bool{web: true}
	st.health = map[string]string{web: shownFailing}
	both("the command for credential b.killed failed (killed by a signal)", "the command for credential runner.token failed (exit status 3)")
	st.health = nil
	both("vm.web is not up")

	// Up, and in trouble until its guest reports.
	st.failed = nil
	now := time.Now()
	f.writeTrouble("web", trouble{Since: now.Add(-time.Hour), Last: now, Error: "no report"})
	both("vm.web has been in trouble since")
	st.stopped = map[string]bool{web: true}
	both()
}

// The text of a spec's status is read by scripts: the first column is
// kind.NAME and the second the state, a word, and it exits 0 whatever they are.
func TestStatusColumns(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\nephemeral = true\nhealthy_status = \"ready\"\n" +
		"[vm.off]\nimage = \"x\"\n[vm.bad]\nimage = \"x\"\n")
	f.install()
	f.writeTrouble("web", trouble{Since: time.Now().Add(-time.Hour), Last: time.Now(), Error: "no report"})
	spec, err := os.ReadFile(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	f.writeSpec(string(spec) + "[vm.new]\nimage = \"x\"\n[container.app]\nimage = \"x\"\n")
	st := f.env.systemd.(*fakeState)
	st.stopped = map[string]bool{"spawnah-lab-vm-off.service": true}
	st.failed = map[string]bool{"spawnah-lab-vm-bad.service": true}
	f.out.Reset()
	code := run(f.env, []string{"status", "-f", f.specPath})
	table, notes, _ := strings.Cut(f.out.String(), "\n\n")
	var got []string
	for _, line := range strings.Split(table, "\n") {
		got = append(got, strings.Join(strings.Fields(line)[:2], " "))
	}
	want := []string{"RESOURCE STATE", "network.lan active", "container.app absent", "vm.bad failed", "vm.new absent", "vm.off inactive", "vm.web active"}
	if code != exitOK || !slices.Equal(got, want) || !strings.Contains(notes, "vm.web has been in trouble since") {
		t.Errorf("code %d, %q\n%s", code, got, f.out)
	}
}

// What is not this user's to read is said, and not taken for there being
// nothing.
func TestStatusUnread(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(spec + "ephemeral = true\nhealthy_status = \"ready\"\n[vm.plain]\nimage = \"x\"\n" +
		"[network.wire]\nmode = \"switch\"\n")
	f.install()
	// A switch gives out no addresses, so none of a container's is unread.
	installed, err := os.ReadFile(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	f.writeSpec(string(installed) + "[container.app]\nimage = \"x\"\nnetworks = [\"wire\"]\n")
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=app\nHash=x\nSpec={\"nics\":[{\"network\":\"wire\",\"mac\":\"52:54:00:00:00:01\"}]}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-app.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	// Nothing there is not the same as not to be read.
	if _, out, _ := f.do("status"); strings.Contains(out, "note:") || !strings.Contains(out, "no lease yet") {
		t.Errorf("nothing to read:\n%s", out)
	}
	// Root may read any directory, so one that nobody can look into, for the
	// test, is a file.
	if err := os.MkdirAll(filepath.Join(f.env.dataRoot, resource.DataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.env.dataRoot, resource.ProjectDir("lab")), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"status"}, {"status", "-f", f.specPath}} {
		label := "lab/vm.web"
		if len(args) > 1 {
			label = "vm.web"
		}
		_, out, _ := f.do(args...)
		for _, want := range []string{
			"note: whether these have an address could not be read; run it with sudo to see: " + label + "\n",
			"note: whether these are in trouble could not be read; run it with sudo to see: " + label + "\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%q: missing %q in:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "no lease yet") {
			t.Errorf("%q: says there is no lease:\n%s", args, out)
		}
	}
	if _, out, _ := f.do("status", "--json"); !strings.Contains(out, `"unread": [`) || strings.Contains(out, "note:") {
		t.Errorf("json:\n%s", out)
	}
}
