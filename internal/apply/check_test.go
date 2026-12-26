// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// Everything wrong with a plan is found at once, before any of it is done and
// without a command of the spec's being run.
func TestCheckFindsEveryProblem(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	in := func(name string) string { return filepath.Join(dir, name) }
	ran := in("ran")
	for name, content := range map[string]string{
		"key": "x", "motd": "x", "nul": "x\x00", "sealed.cred": "x", "secret.cred": "x",
		"mint": "#!/bin/sh\ntouch " + ran + "\n", "mint2": "#!/bin/sh\ntouch " + ran + "\n",
	} {
		if err := os.WriteFile(in(name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c, err := config.Parse(`project = "lab"
[vm.one]
image = "quay.io/example/os:1"
bridge = "br9"
data = "64M"
[vm.one.inject]
credentials = { key = "`+in("key")+`", sealed = "`+in("sealed.cred")+`" }
secrets = { pat = "`+in("secret.cred")+`" }
files = { "/etc/a" = "`+in("motd")+`", "/etc/b" = "`+in("motd")+`" }
credential_commands = { gone = ["`+in("mint")+`"], loose = ["`+in("mint2")+`"] }
[vm.two]
disk_import = "sha256:`+strings.Repeat("0", 64)+`"
bridge = "br0"
[container.app]
image = "quay.io/example/app:1"
binds = ["`+in("srv")+`:/srv"]
credentials = { key = "`+in("key")+`" }
env_files = { NONE = "`+in("none")+`", NUL = "`+in("nul")+`", PW = "`+in("sealed.cred")+`" }
`, dir)
	if err != nil {
		t.Fatal(err)
	}
	f.a.SafeProgram = func(path string) error {
		if path == in("mint2") {
			return errors.New("a user other than root can change it")
		}
		return nil
	}
	f.a.Decrypts = func(_ context.Context, name, _ string) error {
		if name == "pat" || name == "PW" {
			return errors.New("embedded name does not match")
		}
		return nil
	}
	actions := plan.Diff(resource.FromConfig(c), nil)
	data := filepath.Join(f.root, resource.DataPath("lab", "one"))
	if err := errors.Join(os.Remove(in("key")), os.Remove(in("mint")), os.Remove(in("motd")),
		os.MkdirAll(filepath.Dir(data), 0o755), os.WriteFile(data, nil, 0o600), os.Truncate(data, 128<<20)); err != nil {
		t.Fatal(err)
	}

	problems, skipped := f.a.Check(context.Background(), actions)
	var got []string
	for _, p := range problems {
		got = append(got, p.Error())
	}
	want := []string{
		"container.app: binds: " + in("srv") + " is not there",
		`container.app: credential "key": ` + in("key") + " is not a file that is there",
		"container.app: env_files.NONE: " + in("none") + " is not a file that is there",
		"container.app: env_files.NUL: " + in("nul") + ": the file has a NUL byte, which an environment variable cannot hold",
		"container.app: " + in("sealed.cred") + ` does not decrypt as "PW": embedded name does not match`,
		`vm.one: credential "key": ` + in("key") + " is not a file that is there",
		"vm.one: " + in("secret.cred") + ` does not decrypt as "pat": embedded name does not match`,
		"vm.one: inject.files: /etc/a: open " + in("motd") + ": no such file or directory",
		"vm.one: inject.files: /etc/b: open " + in("motd") + ": no such file or directory",
		`vm.one: credential "gone": ` + in("mint") + " is not a program that can be run",
		`vm.one: credential "loose": a user other than root can change it`,
		"vm.one: the data disk is 128M and the spec asks for 64M: a disk is never shrunk",
		"vm.one: the host has no interface br9",
		"vm.two: no disk sha256:" + strings.Repeat("0", 64) + " has been imported",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) || len(skipped) != 0 {
		t.Errorf("got:\n%s\nwant:\n%s\nskipped: %v", strings.Join(got, "\n"), strings.Join(want, "\n"), skipped)
	}

	err = f.a.Apply(context.Background(), actions)
	var refused *Refused
	if !errors.As(err, &refused) || len(refused.Problems) != len(want) || hint.Of(err) != "" ||
		!strings.Contains(err.Error(), "14 problems, and nothing was changed: ") {
		t.Errorf("err = %v", err)
	}
	if units, _ := os.ReadDir(f.unitDir); len(f.sd.calls) != 0 || len(units) != 0 || f.builds+f.unpacks != 0 {
		t.Errorf("something was done: %q, %d units", f.sd.calls, len(units))
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a credential command was run: %v", err)
	}
}

// What only root can see is skipped by anyone else, and what they can see is
// still checked.
func TestCheckWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is let see everything")
	}
	f := newFixture(t)
	f.a.Unprivileged = true
	f.a.Decrypts = func(context.Context, string, string) error { t.Error("tried to decrypt"); return nil }
	dir := t.TempDir()
	hidden := filepath.Join(dir, "hidden")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hidden/key", "hidden/mint", "motd", "sealed.cred"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c, err := config.Parse(`project = "lab"
[vm.one]
image = "quay.io/example/os:1"
bridge = "br9"
data = "64M"
[vm.one.inject]
credentials = { key = "`+hidden+`/key", sealed = "`+dir+`/sealed.cred" }
files = { "/etc/motd" = "`+dir+`/motd" }
credential_commands = { token = ["`+hidden+`/mint"] }
[container.app]
image = "quay.io/example/app:1"
env_files = { KEY = "`+hidden+`/key", MOTD = "`+dir+`/motd", PW = "`+dir+`/sealed.cred" }
`, dir)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Dir(filepath.Join(f.root, resource.DataPath("lab", "one")))
	if err := errors.Join(os.MkdirAll(data, 0o755), os.Chmod(data, 0), os.Chmod(hidden, 0), os.Chmod(filepath.Join(dir, "motd"), 0)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = errors.Join(os.Chmod(data, 0o700), os.Chmod(hidden, 0o700)) }) //nolint:gosec // so that the test's directory can be removed

	problems, skipped := f.a.Check(context.Background(), plan.Diff(resource.FromConfig(c), nil))
	if len(problems) != 1 || problems[0].Error() != "vm.one: the host has no interface br9" {
		t.Errorf("problems = %v", problems)
	}
	what := map[string][]string{}
	for _, s := range skipped {
		what[s.ID] = append(what[s.ID], s.What)
	}
	for id, want := range map[string]string{
		"vm.one": `credential "key", that ` + dir + `/sealed.cred decrypts as "sealed", ` +
			`inject.files /etc/motd, the program of credential "token", the data disk`,
		"container.app": `env_files.KEY, env_files.MOTD, that ` + dir + `/sealed.cred decrypts as "PW"`,
	} {
		if got := strings.Join(what[id], ", "); got != want || len(what) != 2 {
			t.Errorf("%s: skipped %s\nwant %s", id, got, want)
		}
	}
}

// The host's own networkd and resolved need not run for a container that asks
// DHCP for its address, but networkd has to be installed.
func TestCheckContainerByDHCP(t *testing.T) {
	f := newFixture(t)
	was := []string{networkd, uplinkResolvConf}
	t.Cleanup(func() { networkd, uplinkResolvConf = was[0], was[1] })
	networkd, uplinkResolvConf = filepath.Join(t.TempDir(), "systemd-networkd"), filepath.Join(t.TempDir(), "resolv.conf")
	c, err := config.Parse("project = \"lab\"\n[container.app]\nimage = \"x\"\nmacvlan = \"eno1\"\naddress = \"dhcp\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	actions := plan.Diff(resource.FromConfig(c), nil)
	problems, _ := f.a.Check(context.Background(), actions)
	if len(problems) != 1 || !strings.HasPrefix(problems[0].Error(), "container.app: "+networkd+" is not there") || !strings.Contains(hint.Of(problems[0]), "install systemd-networkd") {
		t.Errorf("problems = %v", problems)
	}
	if err := os.WriteFile(networkd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if problems, _ := f.a.Check(context.Background(), actions); len(problems) != 0 {
		t.Errorf("problems = %v", problems)
	}
}
