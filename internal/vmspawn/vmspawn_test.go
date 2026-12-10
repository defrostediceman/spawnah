// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"context"
	"errors"
	"os"
	"slices"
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

	// 260's help is in the older, hand-written form.
	f = Parse("systemd 260 (260.1)", help(t, "help-260.txt"))
	var missing []string
	for o := range Since {
		if !f.Has(o) {
			missing = append(missing, o)
		}
	}
	slices.Sort(missing)
	if want := []string{"--bind-volume", "--efi-nvram-state", "--efi-nvram-template", "--firmware-features", BIOS}; !slices.Equal(missing, want) {
		t.Errorf("260 lacks %v, want %v", missing, want)
	}

	// --firmware with no values listed: bios is judged by the version.
	for version, want := range map[string]bool{"systemd 261": true, "systemd 259": false, "": false} {
		if got := Parse(version, "  --firmware=PATH  Select firmware\n").Has(BIOS); got != want {
			t.Errorf("%q: bios %v", version, got)
		}
	}

	// An option named in a wrapped description is not one vmspawn has.
	f = Parse("systemd 259", "  -i --image=FILE     Root image\n"+
		"     --bind=PATH       Mount a path, or with\n"+
		"                       --ephemeral a snapshot\n")
	if !f.Has("--image") || !f.Has("--bind") || f.Has("--ephemeral") {
		t.Errorf("wrapped: %v", f.options)
	}
}

func TestCheck(t *testing.T) {
	f := Parse("systemd 260 (260.1)", help(t, "help-260.txt"))
	if err := f.Check([]string{"--image", "--keep-unit", "--tpm-state", "--ephemeral"}); err != nil {
		t.Error(err)
	}
	// Those done without are not missing; those that cannot be are named once.
	err := f.Check([]string{"--image", "--efi-nvram-state", "--firmware-features", "--bind-volume", "--efi-nvram-template", "--firmware-features"})
	if err == nil || err.Error() != "this host's systemd-vmspawn (systemd 260) has no --firmware-features, --efi-nvram-template" ||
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
