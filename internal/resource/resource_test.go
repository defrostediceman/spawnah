// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
)

const spec = `
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[network.dmz]
mode = "isolated"
subnet = "10.60.0.0/24"

[vm.web]
image = "quay.io/fedora/fedora-bootc:45"
memory = "4G"
networks = ["lan"]
`

func load(t *testing.T, toml string) []Resource {
	t.Helper()
	c, err := config.Parse(toml, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return FromConfig(c)
}

func TestFromConfig(t *testing.T) {
	rs := load(t, spec)
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.ID())
	}
	want := []string{"network.dmz", "network.lan", "vm.web"}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v", ids)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("ids = %v; want %v", ids, want)
		}
	}

	lan, web := rs[1], rs[2]
	if got := lan.Network.Gateway.String(); got != "10.50.0.1" {
		t.Errorf("gateway = %s", got)
	}
	if got := lan.UnitName(); got != "spawnah-lab-net-lan.service" {
		t.Errorf("unit = %s", got)
	}
	if len(lan.Network.Bridge) > 15 {
		t.Errorf("bridge name %q exceeds 15 characters", lan.Network.Bridge)
	}
	if web.VM.Bridge != lan.Network.Bridge {
		t.Errorf("vm bridge %q != network bridge %q", web.VM.Bridge, lan.Network.Bridge)
	}
	if web.VM.Machine != "lab-web" {
		t.Errorf("machine = %s", web.VM.Machine)
	}
}

func TestHashes(t *testing.T) {
	base := load(t, spec)[2]
	same := load(t, spec)[2]
	if base.Hash != same.Hash || base.DiskHash != same.DiskHash {
		t.Error("hashes are not deterministic")
	}

	mem := load(t, spec+"cpus = 4\n")[2]
	if mem.Hash == base.Hash {
		t.Error("changing cpus did not change Hash")
	}
	if mem.DiskHash != base.DiskHash {
		t.Error("changing cpus changed DiskHash")
	}

	disk := load(t, spec+"disk = \"40G\"\n")[2]
	if disk.DiskHash == base.DiskHash {
		t.Error("changing disk did not change DiskHash")
	}
}

func TestBridgeNamesDiffer(t *testing.T) {
	if BridgeName("lab", "lan") == BridgeName("lab2", "lan") {
		t.Error("bridge names collide across projects")
	}
}

// Re-rendering every unit (a schema bump) must never look like a disk change,
// which would rebuild every VM's disk.
func TestSchemaVersionsAreIndependent(t *testing.T) {
	disk := struct {
		Image string
		Disk  uint64
	}{"quay.io/example/os:1", 10 << 30}
	if hash("1", disk) == hash("2", disk) {
		t.Error("hash ignores its version")
	}
	web := load(t, spec)[2]
	if web.DiskHash != hash(diskSchema, disk0(web)) {
		t.Error("DiskHash is not derived from diskSchema alone")
	}
}

func disk0(r Resource) any {
	return struct {
		Image string
		Disk  uint64
	}{r.VM.Image, r.VM.Disk}
}
