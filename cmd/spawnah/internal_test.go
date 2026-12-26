// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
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
