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
	write("102/environ", "PATH=/usr/bin\x00container=systemd-nspawn\x00")
	write("102/root/bin/sh", "")
	var gotArgs, gotEnv []string
	f.env.interact = func(args, environ []string) (int, error) {
		gotArgs, gotEnv = args, environ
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
	if got := strings.Join(gotArgs, " "); got != "--target 102 --all --join-cgroup --wd --setuid=follow --setgid=follow -- /bin/sh" {
		t.Errorf("args = %s", got)
	}
	if strings.Join(gotEnv, " ") != "PATH=/usr/bin container=systemd-nspawn TERM=xterm" {
		t.Errorf("env = %q", gotEnv)
	}
	// A command, as root or a number, its arguments its own.
	exec("-u", "root", "web", "--", "ls", "-la")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setuid=0 --setgid=0 -- ls -la") {
		t.Errorf("args = %s", got)
	}
	exec("-u", "1000", "web", "id", "-u")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, "--setuid=1000 --setgid=1000 -- id -u") {
		t.Errorf("args = %s", got)
	}

	for _, c := range []struct {
		args  []string
		setup func()
		want  string
	}{
		{[]string{}, nil, "exec takes a container name"},
		{[]string{"db"}, nil, `no container "db" in the spec`},
		{[]string{"-u", "app", "web"}, nil, "not root or a user number"},
		{[]string{"web"}, func() { write("100/task/100/children", "") }, "lab-web is not running"},
		{[]string{"web"}, func() { leader = "" }, "lab-web is not running"},
		{[]string{"web"}, func() {
			leader = "100"
			write("100/task/100/children", "102")
			if err := os.Remove(filepath.Join(f.env.proc, "102/root/bin/sh")); err != nil {
				t.Fatal(err)
			}
		}, "image has no /bin/sh"},
	} {
		if c.setup != nil {
			c.setup()
		}
		code, out := exec(c.args...)
		if code != exitError || !strings.Contains(out, c.want) || gotArgs != nil {
			t.Errorf("%q: code %d, ran %v\n%s", c.args, code, gotArgs, out)
		}
	}
	// Without a shell, a command still runs.
	if code, _ := exec("web", "/app", "--version"); code != 3 {
		t.Errorf("command without a shell: code %d", code)
	}
	f.env.root = false
	if code, out := exec("web"); code != exitError || !strings.Contains(out, "must be run as root") {
		t.Errorf("not root: code %d\n%s", code, out)
	}
}
