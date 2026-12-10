// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package unit

import (
	"slices"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/vmspawn"
)

// Every option a unit can pass has a release in vmspawn.Since, so none goes
// unchecked.
func TestVMSpawnOptions(t *testing.T) {
	for _, v := range []resource.VM{
		{},
		{Firmware: "bios"},
		{Ephemeral: true, Data: 1, Bridge: "b", TPM: true, ConsoleAutologin: true, Hostname: "h"},
		{SecureBoot: true},
		{SecureBoot: true, SecureBootVars: "v", Credentials: map[string]string{"a": "/a"}},
	} {
		opts := VMSpawnOptions(&v)
		for _, o := range opts {
			if vmspawn.Since[o] == 0 {
				t.Errorf("%+v: %s has no release in vmspawn.Since", v, o)
			}
		}
		if v.Ephemeral && !slices.Contains(opts, "--ephemeral") || v.Firmware == "bios" && !slices.Contains(opts, vmspawn.BIOS) {
			t.Errorf("%+v: %v", v, opts)
		}
	}
}
