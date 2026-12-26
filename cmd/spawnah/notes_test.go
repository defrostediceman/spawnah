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

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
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

// A unit of the project that cannot be read hides none of the others from the
// status of a spec: what is installed keeps its own state.
func TestStatusBrokenUnit(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.writeSpec(spec + "[vm.new]\nimage = \"x\"\n")
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-vm-bad.service"), []byte("[Service]\nExecStart=/bin/true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Discover(f.env.unitDir, "lab"); err == nil {
		t.Fatal("the broken unit was read")
	}
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-vm-web.service": true}
	code, out, _ := f.do("status", "-f", f.specPath)
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		got = append(got, strings.Join(strings.Fields(line)[:2], " "))
	}
	want := []string{"RESOURCE STATE", "network.lan active", "vm.new absent", "vm.web inactive"}
	if code != exitOK || !slices.Equal(got, want) {
		t.Errorf("code %d, %q\n%s", code, got, out)
	}
}

// The host-wide status and the one of a spec say the same of what is
// installed: which card is shown, and in what form, goes by its unit.
func TestStatusFormsAgree(t *testing.T) {
	f := newFixture(t)
	const installed = `project = "lab"
[network.lan]
subnet = "10.50.0.0/24"
[network.san]
subnet = "10.60.0.0/24"
[network.seg]
mode = "switch"
[vm.lan]
image = "x"
networks = ["lan", "san"]
ephemeral = true
healthy_status = "ready"
[vm.switched]
image = "x"
networks = ["seg", "lan"]
[vm.wire]
image = "x"
networks = ["seg"]
[vm.bridge]
image = "x"
bridge = "br0"
mac = "52:54:00:00:00:01"
[vm.bridges]
image = "x"
[[vm.bridges.cards]]
bridge = "br0"
mac = "52:54:00:00:00:02"
[[vm.bridges.cards]]
bridge = "br1"
mac = "52:54:00:00:00:03"
[vm.mixed]
image = "x"
[[vm.mixed.cards]]
bridge = "br0"
mac = "52:54:00:00:00:04"
[[vm.mixed.cards]]
bridge = "br1"
mac = "52:54:00:00:00:05"
[[vm.mixed.cards]]
network = "seg"
mac = "52:54:00:00:00:06"
[vm.alone]
image = "x"
[container.ct-lan]
image = "x"
networks = ["lan"]
[container.ct-switched]
image = "x"
networks = ["seg", "lan"]
[container.ct-wire]
image = "x"
networks = ["seg"]
[container.ct-host]
image = "x"
[container.ct-macvlan]
image = "x"
macvlan = "enp1s0"
address = "192.168.1.50/24"
`
	// Nothing here has been put on the host by up yet.
	edited := strings.NewReplacer(
		"10.50.0.0/24", "10.51.0.0/24", `networks = ["lan", "san"]`, `networks = ["san"]`, `mode = "switch"`, `subnet = "10.70.0.0/24"`,
		"52:54:00:00:00:0", "52:54:00:00:01:0", "192.168.1.50", "192.168.1.51", "macvlan = ", "bridge = ").Replace(installed)
	f.writeSpec(installed)
	f.install()
	t.Chdir(t.TempDir())

	lines := func(args ...string) map[string]string {
		t.Helper()
		code, out, _ := f.do(append([]string{"status"}, args...)...)
		if code != exitOK {
			t.Fatalf("%q: code %d\n%s", args, code, out)
		}
		table, _, _ := strings.Cut(out, "\n\n")
		got := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(table), "\n")[1:] {
			line = strings.TrimPrefix(strings.Join(strings.Fields(line), " "), "lab ")
			if id, rest, _ := strings.Cut(line, " "); strings.Contains(id, ".") {
				got[id] = rest
			}
		}
		return got
	}
	resources := func(args ...string) map[string]string {
		t.Helper()
		code, out, _ := f.do(append([]string{"status", "--json"}, args...)...)
		var got struct{ Resources []statusRow }
		if code != exitOK || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatalf("%q: code %d\n%s", args, code, out)
		}
		rows := map[string]string{}
		for _, r := range got.Resources {
			for i, n := range r.Notes {
				r.Notes[i] = strings.TrimPrefix(n, "lab/")
			}
			r.Project = ""
			data, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			rows[r.ID] = string(data)
		}
		return rows
	}
	agree := func(what string) map[string]string {
		t.Helper()
		all, allRows := lines(), resources()
		for _, spec := range []string{installed, edited} {
			f.writeSpec(spec)
			for _, c := range []struct{ host, one map[string]string }{
				{all, lines("-f", f.specPath)},
				{allRows, resources("-f", f.specPath)},
			} {
				if len(c.host) != 15 || len(c.one) != 15 {
					t.Errorf("%s: %d rows host-wide, %d of the spec", what, len(c.host), len(c.one))
				}
				for id, want := range c.host {
					if c.one[id] != want {
						t.Errorf("%s, spec edited %t: %s\nhost-wide:   %s\nof the spec: %s", what, spec == edited, id, want, c.one[id])
					}
				}
			}
		}
		return all
	}

	cfg, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	first, second := cfg.VMs["lan"].MAC, cfg.VMs["switched"].ExtraMACs[0]
	wants := func(what string, got, want map[string]string) {
		t.Helper()
		for id, w := range want {
			if got[id] != w {
				t.Errorf("%s: %s is %q, want %q", what, id, got[id], w)
			}
		}
	}

	wants("no lease", agree("no lease"), map[string]string{
		"network.lan": "active - 10.50.0.0/24", "vm.lan": "active - no lease yet", "container.ct-lan": "active - no lease yet",
		"container.ct-switched": "active - no lease yet", "container.ct-macvlan": "active - 192.168.1.50",
		"container.ct-host": "active - -", "vm.alone": "active - -",
		"vm.bridge": "active - mac 52:54:00:00:00:01", "vm.bridges": "active - mac 52:54:00:00:00:02", "vm.mixed": "active - mac 52:54:00:00:00:06",
	})

	leases := filepath.Join(f.env.dataRoot, resource.LeaseFile("lab", "lan"))
	if err := os.MkdirAll(filepath.Dir(leases), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leases, []byte(`[{"mac":"`+first+`","ip":"10.50.0.20"},{"mac":"`+second+`","ip":"10.50.0.21"},{"mac":"`+
		cfg.Containers["ct-switched"].ExtraMACs[0]+`","ip":"10.50.0.22"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	wants("leased", agree("leased"), map[string]string{
		"vm.lan": "active - 10.50.0.20", "vm.switched": "active - 10.50.0.21", "container.ct-switched": "active - 10.50.0.22",
	})

	st := f.env.systemd.(*fakeState)
	xs, err := host.Discover(f.env.unitDir, "lab")
	if err != nil {
		t.Fatal(err)
	}
	down := map[string]bool{}
	for _, x := range xs {
		down[x.UnitName()] = true
	}
	for state, set := range map[string]*map[string]bool{"inactive": &st.stopped, "failed": &st.failed, "activating": &st.activating} {
		*set = down
		wants(state, agree(state), map[string]string{
			"vm.lan": state + " - mac " + first, "vm.switched": state + " - mac " + second,
			"container.ct-macvlan": state + " - 192.168.1.50", "network.lan": state + " - 10.50.0.0/24",
		})
		*set = nil
	}

	// As in TestStatusUnread, a file where a directory should be.
	project := filepath.Join(f.env.dataRoot, resource.ProjectDir("lab"))
	if err := os.RemoveAll(project); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wants("not to be read", agree("not to be read"), map[string]string{"vm.lan": "active - mac " + first})
}
