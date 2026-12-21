// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
)

// imageFile is an image's configuration as the prepare unit has podman write
// it.
func imageFile(ic resource.ImageConfig) string {
	var b strings.Builder
	for _, l := range []struct {
		key  string
		vals []string
	}{{"E", ic.Entrypoint}, {"C", ic.Cmd}, {"V", ic.Env}, {"W", []string{ic.WorkingDir}}, {"U", []string{ic.User}}} {
		for _, v := range l.vals {
			b.WriteString(l.key + v + "\x00")
		}
	}
	return b.String() + "\n"
}

// nspawnWords splits a .nspawn list as nspawn does: at spaces, outside
// quotes, which it takes away, keeping any backslash.
func nspawnWords(t *testing.T, s string) []string {
	t.Helper()
	var out []string
	for s = strings.TrimLeft(s, " \t"); s != ""; s = strings.TrimLeft(s, " \t") {
		var w strings.Builder
		for s != "" && s[0] != ' ' && s[0] != '\t' {
			if q := s[0]; q == '"' || q == '\'' {
				end := strings.IndexByte(s[1:], q)
				if end < 0 {
					t.Fatalf("unended quote in %q", s)
				}
				w.WriteString(s[1 : end+1])
				s = s[end+2:]
				continue
			}
			w.WriteByte(s[0])
			s = s[1:]
		}
		out = append(out, w.String())
	}
	return out
}

// settingsHost runs settingsScript for a container of the spec, with the
// image's file as given ("" for none), and returns the settings it wrote.
type settingsHost struct {
	fakeHost
	in, config, root, out, etc string
}

func newSettingsHost(t *testing.T) settingsHost {
	h := newHost(t)
	s := settingsHost{fakeHost: h, in: filepath.Join(h.dir, "lab-web.nspawn.in"), config: filepath.Join(h.dir, "machines/.lab-web.image-config"),
		root: filepath.Join(h.dir, "machines/lab-web"), out: filepath.Join(h.dir, "run/lab-web.nspawn"), etc: filepath.Join(h.dir, "lab-web.nspawn")}
	write(t, s.in, "# Exported by spawnah from container web of project lab.\n# Checksum: sha256:00\n[Exec]\nBoot=no\nProcessTwo=yes\n")
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s settingsHost) run(t *testing.T, ct resource.Container) (string, error) {
	t.Helper()
	program, err := runArgs(&ct)
	if err != nil {
		t.Fatal(err)
	}
	line := "ExecStartPre=" + execLine(append([]string{"/bin/bash", "-ec", settingsScript, "bash", s.in, s.config, s.root, s.out, s.etc}, program...)...)
	if err := s.fakeHost.run(t, line, all); err != nil {
		return "", err
	}
	data, err := os.ReadFile(s.out)
	return string(data), err
}

// The container runs as up would run it: the settings made at its start say
// what Resolve gives up's unit.
func TestSettingsScript(t *testing.T) {
	postgres := resource.ImageConfig{
		Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"postgres"},
		Env:        []string{"PATH=/usr/local/bin:/usr/bin", "PG_MAJOR=17", "TABBED=a\tb", "NOEQUALS", "=empty", "Q=it's"},
		WorkingDir: "/var/lib/postgresql", User: "999:999",
	}
	odd := resource.ImageConfig{Cmd: []string{"/bin/sh", "-c", `echo "hi" 100% $HOME \ end\`, "", "it's"}, User: "0"}
	specs := map[string]resource.Container{
		"nothing":    {},
		"command":    {Command: []string{"postgres", "-c", "max_connections=200", "--setenv=PATH=x", "--"}},
		"entrypoint": {Entrypoint: []string{"/bin/sh"}},
		"both":       {Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", "true"}},
		"settings":   {Env: map[string]string{"PG_MAJOR": "16", "NEW": "x y"}, Workdir: "/srv", User: "1000:1000"},
		"root":       {User: "0"},
	}
	images := map[string]resource.ImageConfig{
		"postgres":     postgres,
		"odd":          odd,
		"no program":   {Env: []string{"A=1"}},
		"line break":   {Cmd: []string{"run"}, Env: []string{"A=one\ntwo"}},
		"control":      {Cmd: []string{"run\x01"}},
		"user, no dir": {Cmd: []string{"run"}, User: "app"},
	}
	for sname, spec := range specs {
		for iname, ic := range images {
			t.Run(sname+" on "+iname, func(t *testing.T) {
				ct := spec
				ct.Machine = "lab-web"
				want, werr := ct.Resolve("", ic)
				s := newSettingsHost(t)
				write(t, filepath.Join(s.root, "usr/bin/getent"), "")
				write(t, s.config, imageFile(ic))
				got, err := s.run(t, ct)
				if werr != nil {
					if err == nil {
						t.Errorf("Resolve: %v; the script took it", werr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Resolve took it; the script: %v", err)
				}
				if info, err := os.Stat(s.out); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("the settings' mode: %v, %v", info, err)
				}
				exported, made, ok := strings.Cut(got, "\n\n# Made at the start, from the image and the spec.\n[Exec]\n")
				if !ok || exported != "# Exported by spawnah from container web of project lab.\n# Made from "+s.in+
					", the image and the spec, at each start: a change here goes at the next.\n[Exec]\nBoot=no\nProcessTwo=yes" {
					t.Fatalf("the settings:\n%s", got)
				}
				env, dir, user := map[string]string{}, "", ""
				var argv []string
				for line := range strings.Lines(made) {
					key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
					switch key {
					case "Environment":
						words := nspawnWords(t, value)
						if len(words) != 1 {
							t.Fatalf("%q", line)
						}
						name, value, _ := strings.Cut(words[0], "=")
						if _, twice := env[name]; twice {
							t.Errorf("%s given twice", name)
						}
						env[name] = value
					case "WorkingDirectory":
						dir = value
					case "User":
						user = value
					case "Parameters":
						argv = nspawnWords(t, value)
					default:
						t.Errorf("%q", line)
					}
				}
				wantDir, wantUser := want.Dir, want.User
				if wantDir == "" {
					wantDir = "/"
				}
				if wantUser == "root" {
					wantUser = ""
				}
				if !maps.Equal(env, want.Env) || dir != wantDir || user != wantUser || !slices.Equal(argv, want.Argv) {
					t.Errorf("got env %q, dir %q, user %q, argv %q\nwant env %q, dir %q, user %q, argv %q",
						env, dir, user, argv, want.Env, wantDir, wantUser, want.Argv)
				}
			})
		}
	}
}

func TestSettingsScriptRefuses(t *testing.T) {
	s := newSettingsHost(t)
	run := resource.Container{Machine: "lab-web", Command: []string{"run"}}
	// A user nspawn cannot look up, as up refuses it.
	write(t, s.config, imageFile(resource.ImageConfig{User: "app"}))
	if _, err := s.run(t, run); err == nil {
		t.Error("a user with no getent to look it up was let start")
	}
	write(t, filepath.Join(s.root, "bin/getent"), "")
	if _, err := s.run(t, run); err != nil {
		t.Error(err)
	}
	// A word no .nspawn file can hold, named, and how to do without it.
	write(t, s.config, imageFile(resource.ImageConfig{Env: []string{`A=it's "q"`}}))
	if _, err := s.run(t, run); err == nil || !strings.Contains(err.Error(),
		"the image's environment variable A, 'A=it'\\''s \"q\"', has both kinds of quote, which a .nspawn file cannot hold: set A in the spec's env") {
		t.Errorf("both kinds of quote: %v", err)
	}
	write(t, s.config, imageFile(resource.ImageConfig{Cmd: []string{"run", `it's "q"`}}))
	if _, err := s.run(t, resource.Container{Machine: "lab-web"}); err == nil || !strings.Contains(err.Error(), "a word of the image's command, ") {
		t.Errorf("both kinds of quote: %v", err)
	}
	// A directory and a user are not lists: nspawn takes them whole.
	write(t, filepath.Join(s.root, "bin/getent"), "")
	write(t, s.config, imageFile(resource.ImageConfig{Cmd: []string{"run"}, WorkingDir: `/a b/it's "q"`, User: "o-dd"}))
	if got, err := s.run(t, resource.Container{Machine: "lab-web"}); err != nil || !strings.HasSuffix(got, "WorkingDirectory=/a b/it's \"q\"\nUser=o-dd\nParameters=run\n") {
		t.Errorf("%v:\n%s", err, got)
	}
	// But nspawn ignores a user with a quote or a backslash, running the
	// program as root, and a line ending in a backslash goes on to the next.
	for _, user := range []string{"o'k", `o"k`, `o\k`} {
		write(t, s.config, imageFile(resource.ImageConfig{Cmd: []string{"run"}, User: user}))
		if _, err := s.run(t, resource.Container{Machine: "lab-web"}); err == nil || !strings.Contains(err.Error(), "which nspawn refuses, running the program as root") {
			t.Errorf("user %q: %v", user, err)
		}
	}
	if _, err := s.run(t, resource.Container{Machine: "lab-web", User: "app"}); err != nil {
		t.Errorf("the spec's user over the image's: %v", err)
	}
	write(t, s.config, imageFile(resource.ImageConfig{Cmd: []string{"run"}, WorkingDir: `/a\`}))
	if _, err := s.run(t, resource.Container{Machine: "lab-web"}); err == nil || !strings.Contains(err.Error(), "ends in a backslash") {
		t.Errorf("a directory ending in a backslash: %v", err)
	}
	_ = os.Remove(filepath.Join(s.root, "bin/getent"))
	// An older export's .nspawn file, which nspawn would read instead.
	write(t, s.config, imageFile(resource.ImageConfig{}))
	write(t, s.etc, "[Exec]\n")
	if _, err := s.run(t, run); err == nil {
		t.Error("ran beside an older export's .nspawn file")
	}
	_ = os.Remove(s.etc)
	// Without the image's file, of a root an older export made, the spec's
	// alone.
	_ = os.Remove(s.config)
	if got, err := s.run(t, run); err != nil || !strings.HasSuffix(got, "WorkingDirectory=/\nParameters=run\n") {
		t.Errorf("%v:\n%s", err, got)
	}
	if _, err := s.run(t, resource.Container{Machine: "lab-web"}); err == nil {
		t.Error("ran with no program")
	}
}
