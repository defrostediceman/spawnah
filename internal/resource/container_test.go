// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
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
	// as the official postgres images have: a tab is quoted in the unit, & a line break is refused
	if run, err := (&Container{}).Resolve("/t", ImageConfig{Cmd: []string{"x"}, Env: []string{"DEPS=a \t\tb"}}); err != nil || run.Env["DEPS"] != "a \t\tb" {
		t.Errorf("a tab in a value: %v, %q", err, run)
	}
	for _, env := range []string{"DEPS=a\nb", "DE\tPS=a"} {
		if _, err := (&Container{}).Resolve("/t", ImageConfig{Cmd: []string{"x"}, Env: []string{env}}); err == nil {
			t.Errorf("%q: accepted", env)
		}
	}
	if _, err := (&Container{}).Resolve("/t", ImageConfig{Cmd: []string{"x\ty"}}); err == nil {
		t.Error("a tab in the program: accepted")
	}
	if _, err := (&Container{}).Resolve("/t", ImageConfig{Cmd: []string{"x"}, WorkingDir: "/a\nb"}); err == nil {
		t.Error("a line break from the image is taken")
	}
}

// An empty command drops the image's, and so is a change from none.
func TestEmptyCommandIsAChange(t *testing.T) {
	hashOf := func(extra string) string {
		c, err := config.Parse("project = \"lab\"\n[container.a]\nimage = \"x\"\n"+extra, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return FromConfig(c)[0].Hash
	}
	if hashOf("") == hashOf("command = []\n") {
		t.Error("an empty command hashes as none")
	}
}

// A variable's value is its file's content less one newline, and what is
// wrong with it is said without it.
func TestEnvValue(t *testing.T) {
	for in, want := range map[string]string{
		"pw\n": "pw", "pw": "pw", "": "", "\n": "", "a\nb\n\n": "a\nb\n", " \"a'$x\\n%d\r\n": " \"a'$x\\n%d\r",
	} {
		if got, err := EnvValue("PW", []byte(in)); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"hunter\x002":                         "NUL byte",
		"hunter\xff":                          "not UTF-8",
		"hunter" + strings.Repeat("2", 1<<17): "larger than",
	} {
		if _, err := EnvValue("PW", []byte(in)); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter") {
			t.Errorf("err = %v; want %q, and not the value", err, want)
		}
	}
}

// The image's own value for a variable read from a file is not passed too.
func TestEnvFilesOverImage(t *testing.T) {
	ct := Container{EnvFiles: map[string]string{"PW": "/etc/pw"}, Command: []string{"/bin/x"}}
	run, err := ct.Resolve("/r", ImageConfig{Env: []string{"PW=changeme", "A=1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := run.Env["PW"]; ok || run.Env["A"] != "1" {
		t.Errorf("env = %v", run.Env)
	}
}
