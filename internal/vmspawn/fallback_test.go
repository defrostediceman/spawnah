// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/hint"
)

func fakeSeaBIOS(t *testing.T) {
	t.Helper()
	bios, dir := SeaBIOS, FirmwareDir
	t.Cleanup(func() { SeaBIOS, FirmwareDir = bios, dir })
	SeaBIOS = filepath.Join(t.TempDir(), "bios-256k.bin")
	if err := os.WriteFile(SeaBIOS, []byte("bios"), 0o644); err != nil {
		t.Fatal(err)
	}
	FirmwareDir = filepath.Join(t.TempDir(), "firmware")
}

func TestFallback(t *testing.T) {
	fakeSeaBIOS(t)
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
	data := []string{"-blockdev", "driver=raw,file.driver=file,file.filename=/var/lib/storage/spawnah-p-v.volume,node-name=spawnah_data",
		"-device", "virtio-blk-pci,drive=spawnah_data"}
	for _, c := range []struct {
		name string
		f    Features
		argv string
		want Plan
	}{
		{"262 as it is", f262, vm + " --secure-boot=no --efi-nvram-state=/d/efi-vars",
			Plan{Argv: strings.Fields(vm + " --secure-boot=no --efi-nvram-state=/d/efi-vars")}},
		{"259 uefi", f259, "/usr/bin/systemd-vmspawn --image=/d/disk.raw --secure-boot=no --efi-nvram-state=/d/efi-vars",
			Plan{Argv: strings.Fields("/usr/bin/systemd-vmspawn --image=/d/disk.raw --secure-boot=no")}},
		// 259 sets no snapshot= on the root, so QEMU's -snapshot fills it in;
		// the data disk is a -blockdev, which -snapshot leaves alone.
		{"259 ephemeral with data", f259, vm + " --firmware=bios", Plan{
			Argv:    strings.Fields("/usr/bin/systemd-vmspawn --machine=m --image=/d/disk.raw --tpm=no --firmware=" + SeaBIOSDescriptor() + " --secure-boot=no"),
			QEMU:    append([]string{"-snapshot"}, data...),
			SeaBIOS: true}},
		// 260 writes snapshot=off on the root without --ephemeral, so it keeps
		// --ephemeral; vmspawn refuses that beside --extra-drive, not -blockdev.
		{"260 ephemeral with data", f260, vm, Plan{
			Argv: strings.Fields("/usr/bin/systemd-vmspawn --machine=m --image=/d/disk.raw --ephemeral --tpm=no"),
			QEMU: data}},
	} {
		got, err := c.f.Fallback(strings.Fields(c.argv))
		if err != nil || !slices.Equal(got.Argv, c.want.Argv) || !slices.Equal(got.QEMU, c.want.QEMU) || got.SeaBIOS != c.want.SeaBIOS {
			t.Errorf("%s: %v\n got %+v\nwant %+v", c.name, err, got, c.want)
		}
		if slices.ContainsFunc(got.Argv, func(a string) bool { return strings.HasPrefix(a, "--extra-drive") }) {
			t.Errorf("%s: --extra-drive", c.name)
		}
	}
	if _, err := os.Stat(SeaBIOSDescriptor()); !os.IsNotExist(err) {
		t.Errorf("Fallback wrote the descriptor: %v", err)
	}

	if err := WriteSeaBIOS(); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Types   []string `json:"interface-types"`
		Mapping struct {
			Mode       string            `json:"mode"`
			Executable map[string]string `json:"executable"`
			Template   map[string]string `json:"nvram-template"`
		} `json:"mapping"`
	}
	raw, err := os.ReadFile(SeaBIOSDescriptor())
	if err == nil {
		err = json.Unmarshal(raw, &doc)
	}
	if err != nil || !slices.Equal(doc.Types, []string{"uefi"}) || doc.Mapping.Mode != "split" || doc.Mapping.Executable["filename"] != SeaBIOS {
		t.Errorf("descriptor: %v\n%s", err, raw)
	}
	if st, err := os.Stat(doc.Mapping.Template["filename"]); err != nil || st.Size() != 128<<10 {
		t.Errorf("vars: %v", err)
	}

	// Secure Boot cannot be done without.
	_, err = f259.Fallback(strings.Fields("/usr/bin/systemd-vmspawn --secure-boot=yes --firmware-features=enrolled-keys --efi-nvram-state=/d/v"))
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
