// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// SeaBIOS is the firmware a BIOS VM boots when vmspawn has no --firmware=bios.
var SeaBIOS = "/usr/share/seabios/bios-256k.bin"

// FirmwareDir holds spawnah's description of SeaBIOS for such a vmspawn.
var FirmwareDir = filepath.Join(resource.DataDir, "firmware")

// SeaBIOSDescriptor is the firmware description vmspawn is given for SeaBIOS.
func SeaBIOSDescriptor() string { return filepath.Join(FirmwareDir, "seabios.json") }

// CanSeaBIOS reports whether SeaBIOS may stand in: it is x86's, though
// seabios-bin installs on any architecture.
func (f Features) CanSeaBIOS() bool { return f.Has("--firmware") && runtime.GOARCH == "amd64" }

// Without says how a VM is run when vmspawn lacks the option, or "" if it
// cannot be.
func (f Features) Without(option string) string {
	switch option {
	case "--ephemeral":
		// What --ephemeral itself does before systemd 261.
		return "QEMU's -snapshot"
	case "--bind-volume":
		return "attached by spawnah"
	case "--efi-nvram-state":
		return "variables not kept"
	case "--firmware-features":
		if f.enrolled != "" {
			return "vendor keys from " + filepath.Base(f.enrolled)
		}
	case BIOS:
		if f.CanSeaBIOS() && f.seaBIOS {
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

// Plan is a unit's systemd-vmspawn command line made fit for this vmspawn.
type Plan struct {
	Argv []string
	// QEMU is what to add to $SYSTEMD_VMSPAWN_QEMU_EXTRA.
	QEMU []string
	// Control says vmspawn serves a control socket.
	Control bool
	// SeaBIOS says WriteSeaBIOS must run before vmspawn starts.
	SeaBIOS bool
}

// Fallback fits a unit's systemd-vmspawn command line to this vmspawn,
// writing nothing. Units are the same on every host, so a vmspawn that gains
// an option is used as it is at the next start.
func (f Features) Fallback(argv []string) (Plan, error) {
	var unmet []string
	p := Plan{Argv: []string{argv[0]}, Control: f.Control()}
	for _, a := range argv[1:] {
		name, _, _ := strings.Cut(a, "=")
		if a == BIOS {
			name = BIOS
		}
		if _, known := Since[name]; !known || f.Has(name) {
			p.Argv = append(p.Argv, a)
			continue
		}
		if f.Without(name) == "" {
			unmet = append(unmet, name)
			continue
		}
		switch name {
		case "--ephemeral":
			// Fills the snapshot= of drives that leave it unset; 259 does.
			p.QEMU = append(p.QEMU, "-snapshot")
		case "--bind-volume":
			// fs:VOLUME[:CONFIG][:OPTIONS], as the unit gives it. A -blockdev
			// is not snapshotted, and keeps the guest's flushes, as
			// --bind-volume does and --extra-drive does not.
			volume, _, _ := strings.Cut(strings.TrimPrefix(a, "--bind-volume=fs:"), ":")
			if volume == "" || strings.ContainsAny(volume, "/, \t\"'\\") {
				return Plan{}, fmt.Errorf("%s: not a volume spawnah names", a)
			}
			p.QEMU = append(p.QEMU,
				"-blockdev", "driver=raw,file.driver=file,file.filename="+filepath.Join(resource.StorageDir, volume+".volume")+",node-name=spawnah_data",
				"-device", "virtio-blk-pci,drive=spawnah_data")
		case "--efi-nvram-state":
		case "--firmware-features":
			// Given a description, vmspawn copies its enrolled variables
			// afresh at each start, and turns on SMM.
			if a != "--firmware-features=enrolled-keys" {
				return Plan{}, fmt.Errorf("%s: only enrolled-keys is done without --firmware-features", a)
			}
			p.Argv = append(p.Argv, "--firmware="+f.enrolled)
		case BIOS:
			p.Argv = append(p.Argv, "--firmware="+SeaBIOSDescriptor(), "--secure-boot=no")
			p.SeaBIOS = true
		}
	}
	if len(unmet) > 0 {
		return Plan{}, f.Check(unmet)
	}
	return p, nil
}

// vmspawn before --firmware=bios takes only UEFI descriptors, so SeaBIOS is
// described as split flash, with an empty store it never uses.
const seaBIOSVars = 128 << 10

// WriteSeaBIOS writes the descriptor Fallback names, where it differs.
func WriteSeaBIOS() error {
	if _, err := os.Stat(SeaBIOS); err != nil {
		return hint.New(fmt.Sprintf("a BIOS VM needs %s on a systemd-vmspawn without --firmware=bios", SeaBIOS),
			"install seabios-bin, or systemd 261 or later")
	}
	if err := os.MkdirAll(FirmwareDir, 0o755); err != nil { //nolint:gosec // read by systemd-vmspawn
		return err
	}
	vars := filepath.Join(FirmwareDir, "seabios-vars.raw")
	if err := writeIfChanged(vars, make([]byte, seaBIOSVars)); err != nil {
		return err
	}
	type file struct {
		Filename string `json:"filename"`
		Format   string `json:"format"`
	}
	type target struct {
		Architecture string   `json:"architecture"`
		Machines     []string `json:"machines"`
	}
	doc, err := json.MarshalIndent(struct {
		Description    string   `json:"description"`
		InterfaceTypes []string `json:"interface-types"`
		Mapping        struct {
			Device        string `json:"device"`
			Mode          string `json:"mode"`
			Executable    file   `json:"executable"`
			NVRAMTemplate file   `json:"nvram-template"`
		} `json:"mapping"`
		Targets  []target `json:"targets"`
		Features []string `json:"features"`
		Tags     []string `json:"tags"`
	}{
		Description:    "SeaBIOS, for spawnah's BIOS VMs",
		InterfaceTypes: []string{"uefi"},
		Mapping: struct {
			Device        string `json:"device"`
			Mode          string `json:"mode"`
			Executable    file   `json:"executable"`
			NVRAMTemplate file   `json:"nvram-template"`
		}{"flash", "split", file{SeaBIOS, "raw"}, file{vars, "raw"}},
		Targets:  []target{{"x86_64", []string{"pc-q35-*"}}},
		Features: []string{},
		Tags:     []string{},
	}, "", "  ")
	if err != nil {
		return err
	}
	return writeIfChanged(SeaBIOSDescriptor(), append(doc, '\n'))
}

// FindEnrolled is the first of the firmware descriptions listed, one path to a
// line, that boots this architecture with Secure Boot and vendor keys from a
// template of variables vmspawn can copy.
func FindEnrolled(list []byte) string {
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	for _, path := range strings.Fields(string(list)) {
		raw, err := os.ReadFile(path) //nolint:gosec // a firmware description vmspawn lists
		if err != nil {
			continue
		}
		var d struct {
			Types   []string `json:"interface-types"`
			Mapping struct {
				Device     string `json:"device"`
				Executable struct {
					Filename string `json:"filename"`
				} `json:"executable"`
				Mode     string `json:"mode"`
				Template struct {
					Filename string `json:"filename"`
				} `json:"nvram-template"`
			} `json:"mapping"`
			Targets []struct {
				Architecture string `json:"architecture"`
			} `json:"targets"`
			Features []string `json:"features"`
		}
		if json.Unmarshal(raw, &d) != nil {
			continue
		}
		ours := false
		for _, t := range d.Targets {
			ours = ours || t.Architecture == arch
		}
		m := d.Mapping
		if ours && slices.Contains(d.Types, "uefi") && m.Device == "flash" && (m.Mode == "" || m.Mode == "split") &&
			m.Executable.Filename != "" && m.Template.Filename != "" && slices.Contains(d.Features, "secure-boot") && slices.Contains(d.Features, "enrolled-keys") {
			return path
		}
	}
	return ""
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
