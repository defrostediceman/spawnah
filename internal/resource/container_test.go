// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"slices"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	caddy := ImageConfig{
		Env:        []string{"PATH=/usr/bin:/bin", "XDG_DATA_HOME=/data", "BROKEN"},
		Cmd:        []string{"caddy", "run", "--config", "/etc/caddy/Caddyfile"},
		WorkingDir: "/srv",
	}
	tini := ImageConfig{Entrypoint: []string{"/sbin/tini", "--"}, Cmd: []string{"app"}, User: "1000:1000"}
	for _, c := range []struct {
		name string
		ct   Container
		ic   ImageConfig
		argv []string
		dir  string
		user string
	}{
		{"the image's", Container{}, caddy, caddy.Cmd, "/srv", ""},
		{"command replaces cmd", Container{Command: []string{"caddy", "version"}}, caddy, []string{"caddy", "version"}, "/srv", ""},
		{"command after the entrypoint", Container{Command: []string{"other"}}, tini, []string{"/sbin/tini", "--", "other"}, "", "1000"},
		{"entrypoint drops cmd", Container{Entrypoint: []string{"/bin/sh"}}, tini, []string{"/bin/sh"}, "", "1000"},
		{"entrypoint and command", Container{Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", "true"}}, tini, []string{"/bin/sh", "-c", "true"}, "", "1000"},
		{"spec's workdir and user", Container{Workdir: "/w", User: "0"}, tini, []string{"/sbin/tini", "--", "app"}, "/w", "root"},
	} {
		run, err := c.ct.Resolve("/t", c.ic)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !slices.Equal(run.Argv, c.argv) || run.Dir != c.dir || run.User != c.user || run.Root != "/t" {
			t.Errorf("%s: run = %+v", c.name, run)
		}
	}
	ct := Container{Env: map[string]string{"XDG_DATA_HOME": "/elsewhere", "GREETING": "hi"}}
	run, err := ct.Resolve("/t", caddy)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Env) != 3 || run.Env["PATH"] != "/usr/bin:/bin" || run.Env["XDG_DATA_HOME"] != "/elsewhere" || run.Env["GREETING"] != "hi" {
		t.Errorf("env = %v", run.Env)
	}
	if _, err := (&Container{}).Resolve("/t", ImageConfig{}); err == nil || !strings.Contains(err.Error(), "names no program") {
		t.Errorf("no program: %v", err)
	}
	if _, err := (&Container{}).Resolve("/t", ImageConfig{Cmd: []string{"x"}, WorkingDir: "/a\nb"}); err == nil {
		t.Error("a line break from the image is taken")
	}
}
