// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// SeaBIOS is the firmware a BIOS VM boots when vmspawn has no --firmware=bios.
var SeaBIOS = "/usr/share/seabios/bios-256k.bin"

// FirmwareDir holds spawnah's description of SeaBIOS for such a vmspawn.
var FirmwareDir = filepath.Join(resource.DataDir, "firmware")

// Without says how a VM is run when vmspawn lacks the option, or "" if it
// cannot be.
func (f Features) Without(option string) string {
	switch option {
	case "--ephemeral":
		// What --ephemeral itself does: QEMU's snapshot, writes kept in /var/tmp.
		return "QEMU's -snapshot"
	case "--bind-volume":
		if f.Has("--extra-drive") {
			return "--extra-drive"
		}
	case "--efi-nvram-state":
		return "variables not kept"
	case BIOS:
		if f.Has("--firmware") && f.seaBIOS {
			return "SeaBIOS described by spawnah"
		}
	}
	return ""
}

// Notes says how each of the options vmspawn lacks is done without.
func (f Features) Notes(options []string) []string {
	var out []string
	for _, o := range f.Missing(options) {
		switch w := f.Without(o); {
		case w == "":
		case o == "--efi-nvram-state":
			out = append(out, fmt.Sprintf("%s (systemd %d keeps them)", w, Since[o]))
		default:
			out = append(out, fmt.Sprintf("%s (systemd %d has %s)", w, Since[o], o))
		}
	}
	return out
}

// Unmet is those of the options vmspawn lacks and cannot do without.
func (f Features) Unmet(options []string) []string {
	var out []string
	for _, o := range f.Missing(options) {
		if f.Without(o) == "" {
			out = append(out, o)
		}
	}
	return out
}

// Fallback rewrites a unit's systemd-vmspawn command line for this vmspawn,
// and gives what QEMU is to be passed besides. Units are the same on every
// host, so a vmspawn that gains an option is used as it is at the next start.
func (f Features) Fallback(argv []string) (out, qemu []string, err error) {
	var unmet []string
	out = []string{argv[0]}
	for _, a := range argv[1:] {
		name, _, _ := strings.Cut(a, "=")
		if a == BIOS {
			name = BIOS
		}
		if _, known := Since[name]; !known || f.Has(name) {
			out = append(out, a)
			continue
		}
		if f.Without(name) == "" {
			unmet = append(unmet, name)
			continue
		}
		switch name {
		case "--ephemeral":
			qemu = append(qemu, "-snapshot")
		case "--bind-volume":
			// fs:VOLUME[:CONFIG][:OPTIONS], as the unit gives it.
			volume, _, _ := strings.Cut(strings.TrimPrefix(a, "--bind-volume=fs:"), ":")
			if volume == "" || strings.ContainsAny(volume, "/") {
				return nil, nil, fmt.Errorf("%s: not a volume spawnah names", a)
			}
			out = append(out, "--extra-drive="+filepath.Join(resource.StorageDir, volume+".volume"))
		case "--efi-nvram-state":
		case BIOS:
			path, err := writeSeaBIOS()
			if err != nil {
				return nil, nil, err
			}
			out = append(out, "--firmware="+path, "--secure-boot=no")
		}
	}
	if len(unmet) > 0 {
		return nil, nil, f.Check(unmet)
	}
	// vmspawn refuses --ephemeral beside --extra-drive (systemd 260).
	if i := slices.Index(out, "--ephemeral"); i > 0 && slices.ContainsFunc(out, func(a string) bool { return strings.HasPrefix(a, "--extra-drive=") }) {
		out = slices.Delete(out, i, i+1)
		qemu = append(qemu, "-snapshot")
	}
	return out, qemu, nil
}

// vmspawn before --firmware=bios takes only UEFI descriptors, so SeaBIOS is
// described as split flash, with an empty store it never uses.
const seaBIOSVars = 128 << 10

func writeSeaBIOS() (string, error) {
	if _, err := os.Stat(SeaBIOS); err != nil {
		return "", hint.New(fmt.Sprintf("a BIOS VM needs %s on a systemd-vmspawn without --firmware=bios", SeaBIOS),
			"install seabios-bin, or systemd 261 or later")
	}
	if err := os.MkdirAll(FirmwareDir, 0o755); err != nil { //nolint:gosec // read by systemd-vmspawn
		return "", err
	}
	vars := filepath.Join(FirmwareDir, "seabios-vars.raw")
	descriptor := filepath.Join(FirmwareDir, "seabios.json")
	if err := writeIfChanged(vars, make([]byte, seaBIOSVars)); err != nil {
		return "", err
	}
	doc := fmt.Sprintf(`{
  "description": "SeaBIOS, for spawnah's BIOS VMs",
  "interface-types": ["uefi"],
  "mapping": {
    "device": "flash",
    "mode": "split",
    "executable": {"filename": %q, "format": "raw"},
    "nvram-template": {"filename": %q, "format": "raw"}
  },
  "targets": [{"architecture": "x86_64", "machines": ["pc-q35-*"]}],
  "features": [],
  "tags": []
}
`, SeaBIOS, vars)
	return descriptor, writeIfChanged(descriptor, []byte(doc))
}

func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) { //nolint:gosec // spawnah's own file
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // firmware, read by QEMU
		return err
	}
	return os.Rename(tmp.Name(), path)
}
