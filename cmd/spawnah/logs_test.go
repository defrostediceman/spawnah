// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/internal/hint"
)

func TestLogs(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n")
	var got []string
	f.env.journal = func(_ context.Context, args []string, _, _ io.Writer) (int, error) {
		got = args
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
		// Following, all of it, as podman does, not journalctl's last ten.
		{[]string{"-F", "web"}, "journalctl --unit=spawnah-lab-ct-web.service --no-pager --output=cat --lines=all --follow"},
		{[]string{"--tail=-1", "--timestamps", "web"}, "journalctl --unit=spawnah-lab-ct-web.service --no-pager --output=short-iso --lines=all"},
		{[]string{"-n", "all", "web"}, "journalctl --unit=spawnah-lab-ct-web.service --no-pager --output=cat --lines=all"},
		// A time is one argument, whatever is in it.
		{[]string{"--since", "--output=json 2026", "web"}, "journalctl --unit=spawnah-lab-ct-web.service --no-pager --output=cat --since=--output=json 2026"},
	} {
		if code, out := logs(c.args...); code != exitOK || strings.Join(got, " ") != c.want {
			t.Errorf("%q: code %d, ran %q\n%s", c.args, code, got, out)
		}
	}
	if _, out := logs("db"); !strings.Contains(out, "db's console is not kept in the journal; log_console = true keeps it") {
		t.Errorf("vm without log_console:\n%s", out)
	}
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\nlog_console = true\n")
	if _, out := logs("db"); strings.Contains(out, "log_console") {
		t.Errorf("vm with log_console:\n%s", out)
	}
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{}, "logs takes one VM or container name"},
		{[]string{"web", "db"}, "logs takes one VM or container name"},
		{[]string{"cache"}, `no VM or container "cache" in the spec`},
		{[]string{"-n", "x", "web"}, `-n "x": not a number of lines`},
		{[]string{"-n", "-3", "web"}, `-n "-3": not a number of lines`},
		{[]string{"--tail=", "web"}, `-n "": not a number of lines`},
	} {
		if code, out := logs(c.args...); code != exitError || got != nil || !strings.Contains(out, c.want) {
			t.Errorf("%q: code %d\n%s", c.args, code, out)
		}
	}
}

// journalctl gets no input: what follows in a script is not its, and in the
// background it is not stopped for reading the terminal.
func TestRunJournal(t *testing.T) {
	var out bytes.Buffer
	start := time.Now()
	code, err := runJournal(context.Background(), []string{"sh", "-c", "cat; echo done; exit 3"}, &out, &out)
	if err != nil || code != 3 || out.String() != "done\n" || time.Since(start) > 5*time.Second {
		t.Errorf("code %d, err %v, out %q", code, err, out.String())
	}
	if _, err := runJournal(context.Background(), []string{"spawnah-test-no-journalctl"}, &out, &out); err == nil ||
		hint.Of(err) != "journalctl comes with systemd" {
		t.Errorf("missing: %v", err)
	}
}
