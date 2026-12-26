// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/host"
)

func TestExec(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n")
	f.env.proc = t.TempDir()
	leader := "100"
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "machinectl" || strings.Join(args, " ") != "show lab-web --property=Leader --value" {
			t.Errorf("ran %s %q", name, args)
		}
		if leader == "" {
			return nil, errors.New("no machine")
		}
		return []byte(leader + "\n"), nil
	}
	write := func(path, content string) {
		p := filepath.Join(f.env.proc, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("100/task/100/children", "102 ")
	write("102/status", "Name:\tcaddy\nPPid:\t100\nUid:\t0\n")
	write("102/cgroup", "0::/system.slice/spawnah-lab-ct-web.service/payload\n")
	write("102/environ", "HOME=/root\x00PATH=/usr/bin:/bin\x00")
	var gotArgs, gotEnv []string
	var gotMode console.Mode
	f.env.interact = func(args, environ []string, mode console.Mode) (int, error) {
		gotArgs, gotEnv, gotMode = args, environ, mode
		return 3, nil
	}
	exec := func(args ...string) (int, string) {
		f.out.Reset()
		gotArgs = nil
		return run(f.env, append([]string{"exec", "-f", f.specPath}, args...)), f.out.String()
	}
	t.Setenv("TERM", "xterm")

	// A shell, as the program's user, with its environment and the terminal.
	if code, out := exec("web"); code != 3 {
		t.Fatalf("code %d\n%s", code, out)
	}
	want := "nsenter --target 102 --all --join-cgroup --wd --env --setuid=follow --setgid=follow -- /bin/sh -c"
	if got := strings.Join(gotArgs, " "); got != want+" TERM=xterm exec /bin/sh" {
		t.Errorf("args = %s", got)
	}
	// The container's environment is nsenter's to take once inside: the
	// container must have no say in how nsenter itself runs on the host.
	if strings.Join(gotEnv, " ") != "PATH=/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Errorf("env = %q", gotEnv)
	}
	// A program that has written its title over its environment, as nginx
	// does, leaves none for --env to apply: nsenter keeps the PATH it is
	// given, a container's default, and still never the container's.
	write("102/environ", " nginx -g daemon off;\x00\x00\x00\x00")
	exec("web", "sh")
	if got := strings.Join(gotArgs, " "); got != "nsenter --target 102 --all --join-cgroup --wd --setuid=follow --setgid=follow -- sh" {
		t.Errorf("args = %s", got)
	}
	if strings.Join(gotEnv, " ") != "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Errorf("env = %q", gotEnv)
	}
	write("102/environ", "HOME=/root\x00PATH=/usr/bin:/bin\x00")
	t.Setenv("TERM", "x; rm -rf /")
	exec("web")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setgid=follow -- /bin/sh") {
		t.Errorf("args = %s", got)
	}
	t.Setenv("TERM", "xterm")
	exec("-u", "root", "web", "--", "ls", "-la")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setuid=0 --setgid=0 -- ls -la") {
		t.Errorf("args = %s", got)
	}
	exec("-u", "1000", "web", "id", "-u")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setuid=1000 --setgid=1000 -- id -u") || gotMode != console.Auto {
		t.Errorf("args = %s, mode %d", got, gotMode)
	}
	for _, c := range []struct {
		args []string
		mode console.Mode
		tail string
	}{
		{[]string{"-it", "web", "sh"}, console.Terminal, "-- sh"},
		{[]string{"-ti", "-u", "root", "web"}, console.Terminal, "--setgid=0 -- /bin/sh -c TERM=xterm exec /bin/sh"},
		{[]string{"-i", "web", "cat"}, console.Pipes, "-- cat"},
		{[]string{"-t", "web", "top"}, console.Terminal, "-- top"},
		{[]string{"-i", "-t", "web"}, console.Terminal, "-- /bin/sh -c TERM=xterm exec /bin/sh"},
		{[]string{"web", "ls", "-it"}, console.Auto, "-- ls -it"},
		{[]string{"-u", "1000", "web", "--", "grep", "-ti", "x"}, console.Auto, "-- grep -ti x"},
		{[]string{"--u", "0", "-it", "web"}, console.Terminal, "--setuid=0 --setgid=0 -- /bin/sh -c TERM=xterm exec /bin/sh"},
	} {
		exec(c.args...)
		if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, c.tail) || gotMode != c.mode {
			t.Errorf("%q: args = %s, mode %d", c.args, got, gotMode)
		}
	}

	for _, c := range []struct {
		args  []string
		setup func()
		want  string
	}{
		{[]string{}, nil, "exec takes a VM or container name"},
		{[]string{"db"}, nil, `no VM or container "db" in the spec`},
		{[]string{"-u", "app", "web"}, nil, "not root or a user number"},
		{[]string{"--console", "web"}, nil, "--console is for a VM: a container has no console"},
		{[]string{"web"}, func() { write("100/task/100/children", "") }, "lab-web is not running"},
		{[]string{"web"}, func() { leader = "" }, "lab-web is not running"},
		// A number that has passed to another process is not the program.
		{[]string{"web"}, func() {
			leader = "100"
			write("100/task/100/children", "102")
			write("102/status", "PPid:\t1\n")
		}, "lab-web is not running"},
		{[]string{"web"}, func() {
			write("102/status", "PPid:\t100\n")
			write("102/cgroup", "0::/user.slice/session-1.scope\n")
		}, "lab-web is not running"},
	} {
		if c.setup != nil {
			c.setup()
		}
		code, out := exec(c.args...)
		if code != exitError || !strings.Contains(out, c.want) || gotArgs != nil {
			t.Errorf("%q: code %d, ran %v\n%s", c.args, code, gotArgs, out)
		}
	}
	write("102/cgroup", "0::/system.slice/spawnah-lab-ct-web.service/payload\n")
	if code, _ := exec("web", "/app", "--version"); code != 3 {
		t.Errorf("command without a shell: code %d", code)
	}
	f.env.root = false
	if code, out := exec("web"); code != exitError || !strings.Contains(out, "must be run as root") {
		t.Errorf("not root: code %d\n%s", code, out)
	}
}

// With no spec, exec finds what to run in from what is installed, by the
// names spawnah ps shows.
func TestExecWithoutSpec(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[vm.runner1]\nimage = \"x\"\n[env.dev.vm.api]\nimage = \"x\"\n")
	f.install()
	// a container's unit, as up writes one, needs its image unpacked
	ct := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=web\nHash=x\nBase=t1\nSpec={}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-web.service"), []byte(ct), 0o644); err != nil {
		t.Fatal(err)
	}
	f.writeSpec("project = \"ci\"\n[vm.runner1]\nimage = \"x\"\n")
	f.install()
	// Not spawnah's names: a-b's c would be the machine of a's b-c. And a
	// network's unit, broken, is none of exec's business.
	for file, unit := range map[string]string{
		"spawnah-a-b-vm-c.service":    "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=a-b\nKind=vm\nName=c\nHash=x\nSpec={}\n",
		"spawnah-other-net-x.service": "[Service]\nExecStart=/bin/true\n",
	} {
		if err := os.WriteFile(filepath.Join(f.env.unitDir, file), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(t.TempDir()) // no spawnah.toml here
	var shown []string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "machinectl" && len(args) > 1 && args[0] == "show" {
			shown = append(shown, args[1])
		}
		return nil, errors.New("not running")
	}
	exec := func(args ...string) (int, string, []string) {
		f.out.Reset()
		shown = nil
		return run(f.env, append([]string{"exec"}, args...)), f.out.String(), shown
	}
	for arg, machine := range map[string]string{
		"lab/vm.runner1": "lab-runner1", "ci/runner1": "ci-runner1", "container.web": "lab-web",
		"web": "lab-web", "vm.dev-api": "lab-dev-api", "lab/dev-api": "lab-dev-api",
	} {
		code, out, got := exec(arg, "true")
		if code != exitError || len(got) == 0 || got[0] != machine || !strings.Contains(out, "is not running") {
			t.Errorf("exec %s: code %d, machinectl show %q\n%s", arg, code, got, out)
		}
	}
	// In two projects: the one meant is asked for.
	if code, out, got := exec("vm.runner1"); code != exitError || len(got) != 0 ||
		!strings.Contains(out, `"vm.runner1" is installed more than once`) || !strings.Contains(out, "ci/vm.runner1, lab/vm.runner1") {
		t.Errorf("ambiguous: code %d, %q\n%s", code, got, out)
	}
	for _, arg := range []string{"nope", "lab/vm.web", "ci/web", "network.x", "vm.lab/runner1", "a-b/c", "vm.c"} {
		if code, out, got := exec(arg); code != exitError || len(got) != 0 || !strings.Contains(out, "is installed") {
			t.Errorf("exec %s: code %d, %q\n%s", arg, code, got, out)
		}
	}
	// A spec named that is missing is an error, as before.
	if code, out, _ := exec("-f", "gone.toml", "web"); code != exitError || !strings.Contains(out, "-f FILE") {
		t.Errorf("missing -f: code %d\n%s", code, out)
	}
}

// With a spec, exec takes ps's names too.
func TestExecPsNames(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[vm.runner1]\nimage = \"x\"\n[container.web]\nimage = \"x\"\n")
	var shown []string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "machinectl" && len(args) > 1 && args[0] == "show" {
			shown = append(shown, args[1])
		}
		return nil, errors.New("not running")
	}
	for arg, machine := range map[string]string{"vm.runner1": "lab-runner1", "runner1": "lab-runner1", "container.web": "lab-web",
		"lab/vm.runner1": "lab-runner1", "lab/web": "lab-web"} {
		f.out.Reset()
		shown = nil
		if code := run(f.env, []string{"exec", "-f", f.specPath, arg, "true"}); code != exitError || len(shown) == 0 || shown[0] != machine {
			t.Errorf("exec %s: code %d, machinectl show %q\n%s", arg, code, shown, f.out.String())
		}
	}
	for _, arg := range []string{"container.runner1", "ci/vm.runner1"} {
		f.out.Reset()
		if code := run(f.env, []string{"exec", "-f", f.specPath, arg}); code != exitError || !strings.Contains(f.out.String(), "no VM or container") {
			t.Errorf("%s: code %d\n%s", arg, code, f.out.String())
		}
	}
}

// A guest whose name starts with another kind's word is found once, and only
// as what it is.
func TestDiscoverKindWordInName(t *testing.T) {
	f := newFixture(t)
	f.writeSpec(`
project = "lab"

[network.vm-lan]
subnet = "10.50.0.0/24"

[vm.ct-a]
image = "quay.io/fedora/fedora-bootc:45"
networks = ["vm-lan"]
`)
	f.install()
	all, err := host.DiscoverAll(f.env.unitDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Errorf("DiscoverAll found %d resources, not 2: %+v", len(all), all)
	}
	guests, err := host.DiscoverGuests(f.env.unitDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(guests) != 1 {
		t.Errorf("DiscoverGuests found %d, not 1 (the VM)", len(guests))
	}
	f.out.Reset()
	e := f.env
	e.json = true
	if _, err := cmdHostStatus(context.Background(), e, false); err != nil {
		t.Fatal(err)
	}
	var st struct{ Resources []statusRow }
	if err := json.Unmarshal(f.out.Bytes(), &st); err != nil || len(st.Resources) != 2 {
		t.Errorf("host status has %d rows, not 2: %v %s", len(st.Resources), err, f.out)
	}
	if cfg, err := installedTargets(f.env, []string{"ct-a"}, false); err != nil || len(cfg.VMs) != 1 || len(cfg.Containers) != 0 {
		t.Errorf("exec's target: %+v %v", cfg, err)
	}
}

// Only a PATH that can find something counts as the program's: one cut short
// by what was written over it, or empty, or none at all, does not.
func TestHasPath(t *testing.T) {
	f := newFixture(t)
	f.env.proc = t.TempDir()
	for environ, want := range map[string]bool{
		"HOME=/root\x00PATH=/usr/bin:/bin\x00": true,
		"PATH=/usr/local/bin\x00":              true,
		" nginx -g daemon off;\x00\x00\x00":    false,
		"HOME=/root\x00PATH=/usr/lo\x00":       true,
		"HOME=/root\x00PATH=usr/bin\x00":       false,
		"PATH=\x00":                            false,
		"PATH=/usr/bin:\x00":                   false,
		"PATH=/usr/bin:bi\x00":                 false,
	} {
		if err := os.MkdirAll(filepath.Join(f.env.proc, "7"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.env.proc, "7", "environ"), []byte(environ), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := f.env.hasPath("7"); got != want {
			t.Errorf("%q: %v", environ, got)
		}
	}
	if f.env.hasPath("8") {
		t.Errorf("a process whose environment cannot be read has a PATH")
	}
}
