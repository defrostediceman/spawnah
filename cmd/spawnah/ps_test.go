// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With no name, what status shows of what is up, and nothing of the rest.
func TestPsLists(t *testing.T) {
	f := newFixture(t)
	f.install()
	ps := func() string {
		f.out.Reset()
		if code := run(f.env, []string{"ps", "-f", f.specPath}); code != exitOK {
			t.Fatalf("code %d\n%s", code, f.out)
		}
		return f.out.String()
	}
	if out := ps(); !strings.Contains(out, "vm.web") || strings.Contains(out, "network.lan") {
		t.Errorf("up:\n%s", out)
	}
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-vm-web.service": true}
	if out := ps(); strings.Contains(out, "vm.web") || !strings.Contains(out, "RESOURCE") {
		t.Errorf("stopped:\n%s", out)
	}
}

// With a container's, its processes, as it numbers them and its users.
func TestPsContainer(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n")
	f.env.proc = t.TempDir()
	f.env.cgroup = t.TempDir()
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("100\n"), nil
	}
	write := func(root, path, content string) {
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	unitGroup := "/system.slice/spawnah-lab-ct-web.service"
	group := unitGroup + "/payload"
	uidMap := "         0  123076608      65536\n"
	proc := func(pid, nspid, uid, rss, stat, cmdline string) {
		write(f.env.proc, pid+"/status", "Name:\tx\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\nNSpid:\t"+nspid+"\nVmRSS:\t"+rss+" kB\n")
		write(f.env.proc, pid+"/stat", pid+" "+stat)
		write(f.env.proc, pid+"/cmdline", cmdline)
		write(f.env.proc, pid+"/uid_map", uidMap)
		write(f.env.proc, pid+"/cgroup", "0::"+group+"\n")
	}
	// The init, moved by root in the container into a group of its own.
	proc("100", "100\t1", "123076608", "0", "(sd-stubinit) S 1 0 0 0 0 0 0 0 0 0 0 0 0", "")
	write(f.env.proc, "100/cgroup", "0::"+group+"/hide\n")
	proc("102", "102\t2", "123076608", "20480", "(caddy) S 100 0 0 0 0 0 0 0 0 0 6150 50 0", "caddy\x00run\x00")
	// One that set its command to move the cursor, and a user it was given.
	proc("130", "130\t7", "123077608", "1024", "(a) b) S 1 0 0 0 0 0 0 0 0 0 1 1 0", "sh\x00-c\x00\x1b[2J\x00")
	// nsenter, outside the namespace of what it runs.
	proc("129", "129", "0", "900", "(nsenter) S 1 0 0 0 0 0 0 0 0 0 0 0 0", "nsenter\x00--all\x00")
	// One in a PID and user namespace the container made: the container's
	// numbers for it, not those of its own namespaces.
	proc("140", "140\t9\t1", "123076708", "4", "(s) S 1 0 0 0 0 0 0 0 0 0 0 0 0", "sleep\x00inf\x00")
	write(f.env.proc, "140/uid_map", "0 100 1\n")
	// nspawn itself, beside the payload.
	proc("99", "99", "0", "900", "(systemd-nspawn) S 1 0 0 0 0 0 0 0 0 0 0 0 0", "systemd-nspawn\x00")
	write(f.env.proc, "99/cgroup", "0::"+unitGroup+"/supervisor\n")
	// A number listed as the container's that has passed to another
	// container's process since.
	proc("150", "150\t3", "123076608", "4", "(t) S 1 0 0 0 0 0 0 0 0 0 0 0 0", "secret\x00")
	write(f.env.proc, "150/cgroup", "0::/system.slice/other.service/payload\n")
	write(f.env.cgroup, unitGroup+"/supervisor/cgroup.procs", "99\n")
	write(f.env.cgroup, group+"/cgroup.procs", "102\n129\n150\n")
	write(f.env.cgroup, group+"/hide/cgroup.procs", "100\n")
	write(f.env.cgroup, group+"/sub/cgroup.procs", "130\n140\n")

	ps := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, append([]string{"ps", "-f", f.specPath}, args...)), f.out.String()
	}
	code, out := ps("web")
	if code != exitOK {
		t.Fatalf("code %d\n%s", code, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{
		"PID  USER  TIME  RSS    COMMAND",
		"1    root  0:00  -      [x]",
		"2    root  1:02  20.0M  caddy run",
		"7    1000  0:00  1.0M   sh -c ?[2J",
		"9    100   0:00  4K     sleep inf",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}

	// podman's top: the same, and only with a name.
	f.out.Reset()
	if code := run(f.env, []string{"top", "-f", f.specPath, "web"}); code != exitOK || f.out.String() != out {
		t.Errorf("top: code %d\n%s", code, f.out)
	}
	for _, args := range [][]string{{"top", "-f", f.specPath}, {"top", "-f", f.specPath, "web", "db"}} {
		f.out.Reset()
		if code := run(f.env, args); code != exitError || !strings.Contains(f.out.String(), "top takes one VM or container name") {
			t.Errorf("%v: code %d\n%s", args, code, f.out)
		}
	}

	f.out.Reset()
	if code := run(f.env, []string{"top", "--json", "-f", f.specPath, "web"}); code != exitOK || !strings.Contains(f.out.String(), `"processes"`) {
		t.Errorf("top --json: code %d\n%s", code, f.out)
	}
	f.env.root = false
	f.out.Reset()
	if code := run(f.env, []string{"top", "-f", f.specPath, "web"}); code != exitError || !strings.Contains(f.out.String(), "top must be run as root") {
		t.Errorf("top not as root: code %d\n%s", code, f.out)
	}
	f.env.root = true

	code, out = ps("--json", "web")
	var got struct {
		Processes []psRow `json:"processes"`
	}
	if code != exitOK || json.Unmarshal([]byte(out), &got) != nil || len(got.Processes) != 4 ||
		got.Processes[2].Command[2] != "\x1b[2J" || got.Processes[1].CPU != 62 || got.Processes[1].RSS != 20480*1024 {
		t.Errorf("json: code %d\n%s", code, out)
	}

	for _, c := range []struct {
		args  []string
		setup func()
		want  string
	}{

		{[]string{"cache"}, nil, `no VM or container "cache" in the spec`},
		{[]string{"web", "db"}, nil, "unexpected argument"},
		// A leader of another unit's is not the container's.
		{[]string{"web"}, func() { write(f.env.proc, "100/cgroup", "0::/system.slice/other.service\n") }, "lab-web is not running"},
		{[]string{"web", "--json"}, nil, "unexpected argument"},
		{[]string{"web"}, func() {
			write(f.env.proc, "100/cgroup", "0::/system.slice/spawnah-lab-ct-web.service/../../x\n")
		}, "lab-web is not running"},
	} {
		if c.setup != nil {
			c.setup()
		}
		if code, out := ps(c.args...); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%q: code %d\n%s", c.args, code, out)
		}
	}
	f.env.root = false
	if code, out := ps("web"); code != exitError || !strings.Contains(out, "must be run as root") {
		t.Errorf("not root: code %d\n%s", code, out)
	}
}
