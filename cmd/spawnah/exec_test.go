// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/console"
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
	// A terminal name that is not one is left out.
	t.Setenv("TERM", "x; rm -rf /")
	exec("web")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setgid=follow -- /bin/sh") {
		t.Errorf("args = %s", got)
	}
	t.Setenv("TERM", "xterm")
	// A command, as root or a number, its arguments its own.
	exec("-u", "root", "web", "--", "ls", "-la")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setuid=0 --setgid=0 -- ls -la") {
		t.Errorf("args = %s", got)
	}
	exec("-u", "1000", "web", "id", "-u")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setuid=1000 --setgid=1000 -- id -u") || gotMode != console.Auto {
		t.Errorf("args = %s, mode %d", got, gotMode)
	}
	// podman's -it, -i and -t; after the name, they are the command's.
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
	// A command still runs.
	if code, _ := exec("web", "/app", "--version"); code != 3 {
		t.Errorf("command without a shell: code %d", code)
	}
	f.env.root = false
	if code, out := exec("web"); code != exitError || !strings.Contains(out, "must be run as root") {
		t.Errorf("not root: code %d\n%s", code, out)
	}
}
