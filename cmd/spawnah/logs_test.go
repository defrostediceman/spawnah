// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/console"
)

func TestLogs(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n")
	var got []string
	f.env.interact = func(args, _ []string, mode console.Mode) (int, error) {
		got = args
		if mode != console.Pipes {
			t.Errorf("mode %d", mode)
		}
		return 0, nil
	}
	logs := func(args ...string) (int, string) {
		f.out.Reset()
		got = nil
		return run(f.env, append([]string{"logs", "-f", f.specPath}, args...)), f.out.String()
	}
	// Not root: the journal decides.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"web"}, "journalctl --unit=spawnah-lab-ct-web.service --no-pager --output=cat"},
		{[]string{"--follow", "-n", "20", "--since", "-1h", "-t", "web"},
			"journalctl --unit=spawnah-lab-ct-web.service --no-pager --output=short-iso --lines=20 --since=-1h --follow"},
		{[]string{"-F", "--tail", "0", "db"}, "journalctl --unit=spawnah-lab-vm-db.service --no-pager --output=cat --lines=0 --follow"},
	} {
		if code, out := logs(c.args...); code != exitOK || strings.Join(got, " ") != c.want {
			t.Errorf("%q: code %d, ran %q\n%s", c.args, code, got, out)
		}
	}
	if _, out := logs("db"); !strings.Contains(out, "db's console is not kept in the journal; log_console = true keeps it") {
		t.Errorf("vm without log_console:\n%s", out)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{}, "logs takes one VM or container name"},
		{[]string{"web", "db"}, "logs takes one VM or container name"},
		{[]string{"cache"}, `no VM or container "cache" in the spec`},
		{[]string{"-n", "x", "web"}, "-n x: not a number of lines"},
		{[]string{"-n", "-3", "web"}, "-n -3: not a number of lines"},
	} {
		if code, out := logs(c.args...); code != exitError || got != nil || !strings.Contains(out, c.want) {
			t.Errorf("%q: code %d\n%s", c.args, code, out)
		}
	}
}
