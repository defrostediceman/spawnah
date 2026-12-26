// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// vm-run adds the device a guest reports a kernel panic to for an ephemeral
// VM alone, after what its unit asks QEMU for, and starts the VM without it if
// QEMU lacks it or cannot say.
func TestVMRunAddsPanicDevice(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "qemu-kvm"), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // it has to be executable
		t.Fatal(err)
	}
	const smbios = "-smbios 'type=1,product=a b'"
	const has = "pvpanic options:\n  events=<uint8>\n"
	broken := errors.New("exit status 1")
	for name, c := range map[string]struct {
		unit   string // what the unit sets, "-" for nothing
		kept   bool
		out    string
		err    error
		want   string
		stderr string
	}{
		"unset":          {unit: "-", out: has, want: "-device pvpanic"},
		"empty":          {out: has, want: "-device pvpanic"},
		"joined":         {unit: smbios, out: has, want: smbios + " -device pvpanic"},
		"already there":  {unit: "-device pvpanic", out: has, want: "-device pvpanic"},
		"keeps its disk": {unit: smbios, kept: true, out: has, want: smbios},
		"QEMU lacks it":  {unit: smbios, want: smbios, stderr: "has no pvpanic device"},
		"QEMU fails":     {unit: "-", out: has, err: broken, want: "unset", stderr: "exit status 1"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "sp") // short: a socket's path
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			// vm-run sets both for its child; put back after.
			t.Setenv("RUNTIME_DIRECTORY", "")
			t.Setenv(qemuExtra, c.unit)
			if c.unit == "-" {
				if err := os.Unsetenv(qemuExtra); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			var stderr bytes.Buffer
			e := env{stderr: &stderr, root: true, dataRoot: dir, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if got := name + " " + strings.Join(args, " "); got != filepath.Join(bin, "qemu-kvm")+" -device pvpanic,help" {
					t.Errorf("ran %s", got)
				}
				return []byte(c.out), c.err
			}}
			args := []string{"vm-run", "--socket", filepath.Join(dir, "console")}
			if !c.kept {
				args = append(args, "--runtime", resource.DataDir+"/lab/vms/job/run")
			}
			out := filepath.Join(dir, "out")
			args = append(args, "--", "/bin/sh", "-c", `printf %s "${`+qemuExtra+`-unset}" > "$0"`, out)
			if code := cmdInternal(e, args); code != exitOK {
				t.Fatalf("code %d: %s", code, stderr.String())
			}
			want, said := c.want, c.stderr
			if runtime.GOARCH != "amd64" {
				if want, said = c.unit, ""; want == "-" {
					want = "unset"
				}
			}
			if got, err := os.ReadFile(out); err != nil || string(got) != want {
				t.Errorf("vmspawn is given %q, %v; want %q", got, err, want)
			}
			if !strings.Contains(stderr.String(), said) || said == "" && stderr.Len() > 0 {
				t.Errorf("stderr %q, want %q", stderr.String(), said)
			}
		})
	}
}

// vm-run knows its VM by its console socket's machine name, PROJECT-NAME.
func TestVMOfSocket(t *testing.T) {
	for socket, want := range map[string][2]string{
		"/run/spawnah/lab-web/console":   {"lab", "web"},
		"/run/spawnah/lab-my-vm/console": {"lab", "my-vm"},
		"/run/spawnah/lab/console":       {},
		"/run/spawnah/-web/console":      {},
		"/tmp/x/lab-web/console":         {},
		"/run/spawnah/lab-web/other":     {},
	} {
		project, name, ok := vmOfSocket(socket)
		if ok != (want != [2]string{}) || project != want[0] && ok || name != want[1] && ok {
			t.Errorf("%s: %q %q %v", socket, project, name, ok)
		}
	}
}

// unitsOfCards writes the units of four VMs of the project lab, with cards on
// the host's bridges, on the spec's network and with none.
func unitsOfCards(t *testing.T) string {
	t.Helper()
	c, err := config.Parse(`project = "lab"
[network.lan]
subnet = "10.50.0.0/24"
[vm.a]
image = "x"
bridge = "br9"
[vm.web]
image = "x"
cards = [{ bridge = "br0" }, { network = "lan" }, { bridge = "br0.22" }]
[vm.plain]
image = "x"
networks = ["lan"]
[vm.none]
image = "x"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, r := range resource.FromConfig(c) {
		f := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: dir})
		if err := os.WriteFile(f.Path, []byte(f.Content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// vm-run finds the cards it keeps on their bridges in the VM's unit, those on
// the spec's networks too, and none of another VM's.
func TestVMCards(t *testing.T) {
	dir := unitsOfCards(t)
	lan := resource.BridgeName("lab", "lan")
	for name, want := range map[string][]network.Card{
		"web": {{Tap: "vt-lab-web", Bridge: "br0"}, {Tap: resource.ExtraTap("lab", "web", "network lan"), Bridge: lan},
			{Tap: resource.ExtraTap("lab", "web", "bridge br0.22"), Bridge: "br0.22"}},
		"plain": {{Tap: unit.TapName("lab-plain"), Bridge: lan}},
		"none":  nil,
		"gone":  nil,
	} {
		if got, err := vmCards(dir, "lab", name); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, want)
		}
	}
}

// vm-run keeps those cards on their bridges for as long as it runs, and looks
// after none for a VM that has none.
func TestVMRunKeepsCardsOnBridges(t *testing.T) {
	dir := unitsOfCards(t)
	for name, want := range map[string][]network.Card{
		"a":     {{Tap: "vt-lab-a", Bridge: "br9"}},
		"plain": {{Tap: unit.TapName("lab-plain"), Bridge: resource.BridgeName("lab", "lan")}},
		"none":  nil,
	} {
		kept := make(chan []network.Card, 1)
		ended := make(chan struct{})
		var stderr bytes.Buffer
		e := env{stderr: &stderr, root: true, unitDir: dir, dataRoot: t.TempDir(), keepOnBridges: func(ctx context.Context, cards []network.Card, _ time.Duration, _ func(string, ...any)) {
			kept <- cards
			<-ctx.Done()
			close(ended)
		}}
		// A command that is not there: vm-run ends before it makes its socket.
		code := cmdInternal(e, []string{"vm-run", "--socket", "/run/spawnah/lab-" + name + "/console", "--", filepath.Join(dir, "none")})
		if code != exitError || !strings.Contains(stderr.String(), "no such file") {
			t.Fatalf("%s: code %d: %s", name, code, stderr.String())
		}
		if want == nil {
			select {
			case got := <-kept:
				t.Errorf("%s: looks after %+v", name, got)
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		select {
		case got := <-kept:
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: looks after %+v, want %+v", name, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: its cards are not looked after", name)
		}
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: still looked after once vm-run has ended", name)
		}
	}
}

// ct-run becomes the command it is given, with the variables in its
// environment and on no command line.
func TestCtRun(t *testing.T) {
	was := execve
	t.Cleanup(func() { execve = was })
	var path string
	var argv, environ []string
	execve = func(p string, a, e []string) error {
		path, argv, environ = p, a, e
		return errors.New("not in a test")
	}
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("CT_RUN_PW", "")
	for name, content := range map[string]string{"CT_RUN_PW": "hunter2 \"$x\"\n", "CT_RUN_NUL": "hunter\x002"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctRun := func(args ...string) string {
		var out bytes.Buffer
		if code := cmdInternal(env{root: true, stdout: &out, stderr: &out}, append([]string{"ct-run"}, args...)); code != exitError {
			t.Errorf("%v: exit %d", args, code)
		}
		if strings.Contains(out.String(), "hunter") {
			t.Errorf("%v: prints the value: %s", args, out.String())
		}
		return out.String()
	}
	ctRun("--env", "CT_RUN_PW", "--", "/usr/bin/systemd-nspawn", "--setenv=CT_RUN_PW", "--", "/bin/db", "--env")
	if path != "/usr/bin/systemd-nspawn" || !slices.Equal(argv, []string{"/usr/bin/systemd-nspawn", "--setenv=CT_RUN_PW", "--", "/bin/db", "--env"}) {
		t.Errorf("ran %s %q", path, argv)
	}
	if !slices.Contains(environ, "CT_RUN_PW=hunter2 \"$x\"") {
		t.Error("the variable is not in its environment as the file has it")
	}
	path = ""
	for _, tc := range []struct{ name, want string }{
		{"CT_RUN_NUL", "env_files.CT_RUN_NUL: the file has a NUL byte"},
		{"CT_RUN_NONE", "env_files.CT_RUN_NONE: "},
		{"../x", "not a variable's name"},
	} {
		if out := ctRun("--env", tc.name, "--", "/bin/db"); !strings.Contains(out, tc.want) || path != "" {
			t.Errorf("%s: ran %q, said %q; want %q", tc.name, path, out, tc.want)
		}
	}
}
