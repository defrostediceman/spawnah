// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/defrostediceman/spawnah/internal/hint"
)

func help(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParse(t *testing.T) {
	f := Parse("systemd 262 (262.1-1.fc45)", help(t, "help-262.txt"))
	if f.Version != 262 {
		t.Errorf("version %d", f.Version)
	}
	for o := range Since {
		if !f.Has(o) {
			t.Errorf("262 has no %s", o)
		}
	}

	f = Parse("systemd 259 (259.3)", help(t, "help-older.txt"))
	var missing []string
	for o := range Since {
		if !f.Has(o) {
			missing = append(missing, o)
		}
	}
	for _, o := range []string{"--ephemeral", "--bind-volume", "--efi-nvram-state", "--efi-nvram-template", "--firmware-features", BIOS} {
		if f.Has(o) {
			t.Errorf("older has %s", o)
		}
	}
	if len(missing) != 6 {
		t.Errorf("missing %v", missing)
	}

	// --firmware with no values listed: bios is judged by the version.
	for version, want := range map[string]bool{"systemd 261": true, "systemd 259": false, "": false} {
		if got := Parse(version, "  --firmware=PATH  Select firmware\n").Has(BIOS); got != want {
			t.Errorf("%q: bios %v", version, got)
		}
	}
}

func TestCheck(t *testing.T) {
	f := Parse("systemd 259 (259.3)", help(t, "help-older.txt"))
	if err := f.Check([]string{"--image", "--keep-unit", "--tpm-state"}); err != nil {
		t.Error(err)
	}
	err := f.Check([]string{"--image", "--ephemeral", "--bind-volume", "--ephemeral"})
	if err == nil || err.Error() != "this host's systemd-vmspawn (systemd 259) has no --ephemeral, --bind-volume" ||
		hint.Of(err) != "these need systemd 261 or later; spawnah check lists what this host can run" {
		t.Errorf("%v / %s", err, hint.Of(err))
	}
}

func TestProbe(t *testing.T) {
	run := func(out string, err error) func(context.Context, string, ...string) ([]byte, error) {
		return func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "--version" {
				return []byte("systemd 262 (262.1)\n+PAM\n"), nil
			}
			return []byte(out), err
		}
	}
	if f, err := Probe(context.Background(), run(help(t, "help-262.txt"), nil)); err != nil || !f.Has("--ephemeral") {
		t.Errorf("%v", err)
	}
	// Help not understood, or not there, says nothing is missing.
	for _, r := range []func(context.Context, string, ...string) ([]byte, error){run("whatever\n", nil), run("", errors.New("no"))} {
		if _, err := Probe(context.Background(), r); err == nil {
			t.Error("no error")
		}
	}
}
