// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// vm-run fits the unit's command line to the host's vmspawn at each start.
func TestVMSpawnFallback(t *testing.T) {
	help, err := os.ReadFile("../../internal/vmspawn/testdata/help-259.txt")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemd-vmspawn" && args[0] == "--version":
			return []byte("systemd 259 (259.10-1.fc44)\n"), nil
		case name == "systemd-vmspawn" && args[0] == "--help":
			return help, nil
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

	// What cannot be done without is refused before vmspawn is started.
	if _, err := f.env.vmspawnFallback(strings.Fields("/usr/bin/systemd-vmspawn --secure-boot=yes --firmware-features=enrolled-keys")); err == nil {
		t.Error("secure boot on 259 not refused")
	}

	// Another command, or a vmspawn that cannot be asked, is left as it is.
	f.env.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("gone") }
	if got, err := f.env.vmspawnFallback(argv); err != nil || strings.Join(got.Argv, " ") != strings.Join(argv, " ") || len(got.QEMU) > 0 {
		t.Errorf("unasked: %v %v", err, got)
	}
}
