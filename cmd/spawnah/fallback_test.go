// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/vmspawn"
)

// vm-run fits the unit's command line to the host's vmspawn at each start.
func TestVMSpawnFallback(t *testing.T) {
	help, err := os.ReadFile("../../internal/vmspawn/testdata/help-259.txt")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	firmware := "\n"
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemd-vmspawn" && args[0] == "--version":
			return []byte("systemd 259 (259.10-1.fc44)\n"), nil
		case name == "systemd-vmspawn" && args[0] == "--help":
			return help, nil
		case name == "systemd-vmspawn" && args[0] == "--firmware=list":
			return []byte(firmware), nil
		}
		return nil, errors.New("not found")
	}
	t.Setenv("SYSTEMD_VMSPAWN_QEMU_EXTRA", "-netdev tap,id=nic1")
	argv := strings.Fields("/usr/bin/systemd-vmspawn --image=/d/disk.raw --ephemeral --secure-boot=no --efi-nvram-state=/d/efi-vars")
	got, err := f.env.vmspawnFallback(argv)
	if err == nil {
		err = prepare(got)
	}
	if err != nil || strings.Join(got.Argv, " ") != "/usr/bin/systemd-vmspawn --image=/d/disk.raw --secure-boot=no" ||
		os.Getenv("SYSTEMD_VMSPAWN_QEMU_EXTRA") != "-netdev tap,id=nic1 -snapshot" {
		t.Errorf("%v: %v %q", err, got, os.Getenv("SYSTEMD_VMSPAWN_QEMU_EXTRA"))
	}

	// QEMU's monitor stands in for a control socket, and only for that.
	const qmp = "-qmp unix:/run/spawnah/lab-web/qmp,server=on,wait=off"
	if got := withMonitor(got, "/run/spawnah/lab-web/console"); strings.Join(got.QEMU, " ") != "-snapshot "+qmp {
		t.Errorf("no control socket: %q", got.QEMU)
	}
	if got := withMonitor(vmspawn.Plan{Argv: argv, Control: true}, "/run/spawnah/lab-web/console"); len(got.QEMU) > 0 {
		t.Errorf("a control socket: %q", got.QEMU)
	}

	// What cannot be done without is refused before vmspawn is started.
	sb := strings.Fields("/usr/bin/systemd-vmspawn --secure-boot=yes --firmware-features=enrolled-keys --efi-nvram-state=/d/v")
	if _, err := f.env.vmspawnFallback(sb); err == nil {
		t.Error("secure boot on 259 without enrolled firmware not refused")
	}
	// Vendor keys come from firmware the host describes with them enrolled.
	enrolled := filepath.Join(t.TempDir(), "31-sb-enrolled.json")
	if err := os.WriteFile(enrolled, []byte(`{"interface-types":["uefi"],"mapping":{"device":"flash","mode":"split","executable":{"filename":"/c.fd"},
		"nvram-template":{"filename":"/v.fd"}},"targets":[{"architecture":"x86_64"},{"architecture":"aarch64"}],
		"features":["enrolled-keys","requires-smm","secure-boot"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	firmware = "/nowhere.json\n" + enrolled + "\n"
	if got, err := f.env.vmspawnFallback(sb); err != nil || strings.Join(got.Argv, " ") != "/usr/bin/systemd-vmspawn --secure-boot=yes --firmware="+enrolled {
		t.Errorf("secure boot: %v %v", err, got)
	}

	// Another command, or a vmspawn that cannot be asked, is left as it is.
	f.env.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("gone") }
	if got, err := f.env.vmspawnFallback(argv); err != nil || strings.Join(got.Argv, " ") != strings.Join(argv, " ") || len(got.QEMU) > 0 {
		t.Errorf("unasked: %v %v", err, got)
	}
}
