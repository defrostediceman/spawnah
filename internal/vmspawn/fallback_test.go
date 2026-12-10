// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/hint"
)

func TestFallback(t *testing.T) {
	SeaBIOS = filepath.Join(t.TempDir(), "bios-256k.bin")
	if err := os.WriteFile(SeaBIOS, []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	FirmwareDir = filepath.Join(t.TempDir(), "firmware")
	f259 := Parse("systemd 259 (259.10-1.fc44)", help(t, "help-259.txt"))
	f259.seaBIOS = true
	missing := f259.Missing(slices.Collect(maps.Keys(Since)))
	slices.Sort(missing)
	if want := []string{"--bind-volume", "--efi-nvram-state", "--efi-nvram-template", "--ephemeral", "--firmware-features", BIOS}; !slices.Equal(missing, want) {
		t.Fatalf("259 lacks %v, want %v", missing, want)
	}
	f260 := Parse("systemd 260 (260.1)", help(t, "help-260.txt"))
	f262 := Parse("systemd 262 (262.1)", help(t, "help-262.txt"))
	vm := "/usr/bin/systemd-vmspawn --machine=m --image=/d/disk.raw --ephemeral --bind-volume=fs:spawnah-p-v::read-only=no --tpm=no"
	desc := filepath.Join(FirmwareDir, "seabios.json")
	for _, c := range []struct {
		name string
		f    Features
		argv string
		want string
		qemu []string
	}{
		{"262 as it is", f262, vm + " --secure-boot=no --efi-nvram-state=/d/efi-vars", vm + " --secure-boot=no --efi-nvram-state=/d/efi-vars", nil},
		{"259 uefi", f259, "/usr/bin/systemd-vmspawn --image=/d/disk.raw --secure-boot=no --efi-nvram-state=/d/efi-vars",
			"/usr/bin/systemd-vmspawn --image=/d/disk.raw --secure-boot=no", nil},
		{"259 ephemeral with data", f259, vm + " --firmware=bios",
			"/usr/bin/systemd-vmspawn --machine=m --image=/d/disk.raw --extra-drive=/var/lib/storage/spawnah-p-v.volume --tpm=no --firmware=" + desc + " --secure-boot=no",
			[]string{"-snapshot"}},
		{"260 ephemeral with data", f260, vm,
			"/usr/bin/systemd-vmspawn --machine=m --image=/d/disk.raw --extra-drive=/var/lib/storage/spawnah-p-v.volume --tpm=no",
			[]string{"-snapshot"}},
	} {
		out, qemu, err := c.f.Fallback(strings.Fields(c.argv))
		if err != nil || strings.Join(out, " ") != c.want || !slices.Equal(qemu, c.qemu) {
			t.Errorf("%s: %v\n got %s %v\nwant %s %v", c.name, err, strings.Join(out, " "), qemu, c.want, c.qemu)
		}
	}
	data, err := os.ReadFile(desc)
	if err != nil || !strings.Contains(string(data), `"interface-types": ["uefi"]`) || !strings.Contains(string(data), SeaBIOS) {
		t.Errorf("descriptor: %v\n%s", err, data)
	}
	if st, err := os.Stat(filepath.Join(FirmwareDir, "seabios-vars.raw")); err != nil || st.Size() != 128<<10 {
		t.Errorf("vars: %v", err)
	}

	// Secure Boot cannot be done without.
	_, _, err = f259.Fallback(strings.Fields("/usr/bin/systemd-vmspawn --secure-boot=yes --firmware-features=enrolled-keys --efi-nvram-state=/d/v"))
	if err == nil || !strings.Contains(err.Error(), "has no --firmware-features") || strings.Contains(err.Error(), "efi-nvram-state") {
		t.Errorf("secure boot: %v", err)
	}

	// Without SeaBIOS, BIOS VMs are refused with what to install.
	f259.seaBIOS = false
	if err := f259.Check([]string{"--image", BIOS}); err == nil || !strings.Contains(hint.Of(err), "seabios-bin") {
		t.Errorf("no seabios: %v", err)
	}
	if got := f259.Unmet([]string{"--image", "--ephemeral", "--bind-volume", "--efi-nvram-state"}); len(got) != 0 {
		t.Errorf("unmet %v", got)
	}
	if got := f259.Notes([]string{"--efi-nvram-state"}); !slices.Equal(got, []string{"variables not kept (systemd 261 keeps them)"}) {
		t.Errorf("notes %v", got)
	}
}
