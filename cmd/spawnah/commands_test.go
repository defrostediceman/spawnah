// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
)

// What each command that acts on a spec needs before it runs. It is written
// out here, not read from cliCommands, so that a wrong entry there shows.
func TestCommandNeeds(t *testing.T) {
	type needs struct {
		args              string
		root, lock, login bool
	}
	cases := []needs{
		{args: "plan", login: true},
		{args: "up", root: true, lock: true, login: true},
		{args: "refresh", root: true, lock: true, login: true},
		{args: "down", root: true, lock: true},
		{args: "destroy", root: true, lock: true},
		{args: "start web db", root: true, lock: true},
		{args: "stop web db", root: true, lock: true},
		{args: "restart web db", root: true, lock: true},
		{args: "status"},
		{args: "ps"},
		{args: "ps web", root: true},
		{args: "top web", root: true},
		{args: "cp web:/a b", root: true},
		{args: "inspect web lan"},
		{args: "stats"},
		{args: "stats web db"},
		{args: "exec web ls /", root: true},
		{args: "logs web"},
	}
	for _, c := range cliCommands {
		if c.run == nil {
			continue
		}
		if !slices.ContainsFunc(cases, func(w needs) bool { return strings.Fields(w.args)[0] == c.name }) {
			t.Errorf("%s is not in this test", c.name)
		}
		if c.min > 0 && (c.takes == "" || c.usage == "") {
			t.Errorf("%s: needs an argument, and does not say which", c.name)
		}
	}

	f := newFixture(t)
	f.env.tmpDir, f.env.lockDir = t.TempDir(), t.TempDir()
	unlock, err := lockProject(f.env.lockDir, "busy", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, w := range cases {
		t.Run(w.args, func(t *testing.T) {
			args := strings.Fields(w.args)
			name := args[0]
			// start is the command's start up to its own work, and what it
			// would have done that with.
			start := func(e env) (code int, out string, given *env) {
				c := cliCommands[slices.IndexFunc(cliCommands, func(c cliCommand) bool { return c.name == name })]
				c.run = func(_ context.Context, e env, _ *config.Config) (int, error) {
					given = &e
					return exitOK, nil
				}
				f.out.Reset()
				code = cmdSpec(e, c, append([]string{"-f", f.specPath}, args[1:]...))
				return code, f.out.String(), given
			}

			e := f.env
			f.writeSpec(spec)
			if code, out, given := start(e); (given == nil) != w.root || w.root && (code != exitError || out != "spawnah: "+name+" must be run as root\nhint: run it with sudo\n") {
				t.Errorf("not root: ran %t, code %d\n%s", given != nil, code, out)
			}

			e.root = true
			f.writeSpec(strings.Replace(spec, `"lab"`, `"busy"`, 1))
			code, out, given := start(e)
			wantCode, wantOut := exitOK, ""
			switch {
			case name == "refresh":
				wantOut = "Another spawnah command is changing project busy; nothing was done.\n"
			case w.lock:
				wantCode, wantOut = exitError, "spawnah: another spawnah command is changing project busy\nhint: run it again when that has finished\n"
			}
			if (given == nil) != w.lock || code != wantCode || out != wantOut {
				t.Errorf("project busy: ran %t, code %d\n%s", given != nil, code, out)
			}

			e.lockDir = ""
			f.writeSpec("auth_file = \"/etc/spawnah/auth.cred\"\n" + spec)
			decrypted := false
			e.run = func(context.Context, string, ...string) ([]byte, error) {
				decrypted = true
				return []byte("{}"), nil
			}
			if code, out, given := start(e); given == nil || decrypted != w.login || (given.authPlain != "") != w.login {
				t.Errorf("encrypted auth_file: decrypted %t, code %d\n%s", decrypted, code, out)
			}

			// plan & up go on, to say it with whatever else is wrong. refresh
			// does not: it would settle for an older copy of an image.
			e.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("no key") }
			code, out, given = start(e)
			if name == "refresh" {
				if given != nil || code != exitError || !strings.Contains(out, "auth_file /etc/spawnah/auth.cred could not be decrypted: no key\n") {
					t.Errorf("undecryptable auth_file: ran %t, code %d\n%s", given != nil, code, out)
				}
			} else if given == nil || (given.authErr != nil) != w.login {
				t.Errorf("undecryptable auth_file: ran %t, code %d\n%s", given != nil, code, out)
			}
		})
	}
}

// A command that acts on all of a spec must not take a name and act on the
// rest too. The arguments are looked at first, before who runs it.
func TestCommandArguments(t *testing.T) {
	flagsFirst := "flags go before any other argument"
	for _, c := range []struct{ args, says, hint string }{
		{"plan web", `plan: unexpected argument "web"`, flagsFirst},
		{"up web", `up: unexpected argument "web"`, flagsFirst},
		{"refresh web", `refresh: unexpected argument "web"`, flagsFirst},
		{"down web", `down: unexpected argument "web"`, flagsFirst},
		{"destroy web", `destroy: unexpected argument "web"`, flagsFirst},
		{"status web", `status: unexpected argument "web"`, flagsFirst},
		{"ps web db", `ps: unexpected argument "db"`, psUsage},
		{"top", "top takes one VM or container name", topUsage},
		{"top web db", "top takes one VM or container name", topUsage},
		{"cp web:/a", "cp takes where from and where to", cpUsage},
		{"cp web:/a b c", "cp takes where from and where to", cpUsage},
		{"inspect", "inspect takes the VMs, containers or networks to show", inspectUsage},
		{"exec", "exec takes a VM or container name", execUsage},
		{"logs", "logs takes one VM or container name", logsUsage},
		{"logs web db", "logs takes one VM or container name", logsUsage},
		{"start", "start takes the VMs and containers to start", "usage: spawnah start [-f FILE] NAME...; spawnah up or down for all of them"},
		{"stop", "stop takes the VMs and containers to stop", "usage: spawnah stop [-f FILE] NAME...; spawnah up or down for all of them"},
		{"restart", "restart takes the VMs and containers to restart", "usage: spawnah restart [-f FILE] NAME...; spawnah up or down for all of them"},
	} {
		f := newFixture(t)
		code := run(f.env, strings.Fields(c.args))
		if want := "spawnah: " + c.says + "\nhint: " + c.hint + "\n"; code != exitError || f.out.String() != want {
			t.Errorf("%s: code %d\n%swant\n%s", c.args, code, f.out, want)
		}
	}
}
