// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"net"
	"path/filepath"
	"slices"
	"strings"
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

func TestVMAddresses(t *testing.T) {
	// A VM on a network always has a MAC, the same one every time, so its
	// lease can be found and an address reserved for it.
	web := load(t, spec)[2].VM
	mac, err := net.ParseMAC(web.MAC)
	if err != nil || mac[0]&0x03 != 0x02 {
		t.Fatalf("derived MAC %q is not a locally administered unicast address (%v)", web.MAC, err)
	}
	if again := load(t, spec)[2].VM.MAC; again != web.MAC {
		t.Errorf("derived MAC changed: %s then %s", web.MAC, again)
	}
	two := load(t, spec+"[vm.db]\nimage = \"x\"\nnetworks = [\"lan\"]\n")
	if two[2].VM.MAC == two[3].VM.MAC {
		t.Error("two VMs derived the same MAC")
	}

	fixed := load(t, spec+"mac = \"52:54:00:AA:BB:CC\"\nip = \"10.50.0.10\"\n")[2]
	if fixed.VM.MAC != "52:54:00:aa:bb:cc" || fixed.VM.IP != "10.50.0.10" {
		t.Errorf("mac %q, ip %q", fixed.VM.MAC, fixed.VM.IP)
	}
	if fixed.Hash == load(t, spec)[2].Hash {
		t.Error("a fixed address did not change the VM's hash")
	}
	if fixed.DiskHash != load(t, spec)[2].DiskHash {
		t.Error("a fixed address would rebuild the disk")
	}

	// A VM on no network has no card to give a MAC to.
	alone := load(t, "project = \"lab\"\n[vm.a]\nimage = \"x\"\n")[0].VM
	if alone.MAC != "" {
		t.Errorf("VM with no network has MAC %q", alone.MAC)
	}
}

// A VM given as cards is the VM networks, bridge, mac and ip gave: moving a
// spec to cards restarts nothing.
func TestCardsKeepHash(t *testing.T) {
	bare := strings.Replace(spec, "networks = [\"lan\"]\n", "", 1)
	old := load(t, bare+"networks = [\"lan\", \"dmz\"]\nbridge = \"br0\"\nmac = \"52:54:00:aa:bb:cc\"\nip = \"10.50.0.10\"\n")[2]
	moved := load(t, bare+
		"[[vm.web.cards]]\nnetwork = \"lan\"\nmac = \"52:54:00:aa:bb:cc\"\nip = \"10.50.0.10\"\n"+
		"[[vm.web.cards]]\nnetwork = \"dmz\"\n[[vm.web.cards]]\nbridge = \"br0\"\n")[2]
	if old.Hash != moved.Hash || old.SpecJSON() != moved.SpecJSON() {
		t.Errorf("networks gave\n%s\ncards\n%s", old.SpecJSON(), moved.SpecJSON())
	}
	// A reserved address on a card after the first is the VM's, and changes it.
	fixed := load(t, bare+
		"[[vm.web.cards]]\nnetwork = \"lan\"\nmac = \"52:54:00:aa:bb:cc\"\nip = \"10.50.0.10\"\n"+
		"[[vm.web.cards]]\nnetwork = \"dmz\"\nip = \"10.60.0.9\"\n[[vm.web.cards]]\nbridge = \"br0\"\n")[2]
	if fixed.VM.NICs[0].IP != "10.60.0.9" || fixed.Hash == old.Hash || fixed.DiskHash != old.DiskHash {
		t.Errorf("nics %+v; hash moved %v; disk hash moved %v", fixed.VM.NICs, fixed.Hash != old.Hash, fixed.DiskHash != old.DiskHash)
	}
}

// A guest's cards are listed alike wherever its spec keeps them: a VM's first
// apart from the rest, and a container's first address apart from its cards.
func TestResourceCards(t *testing.T) {
	const (
		mac  = "mac = \"52:54:00:00:00:01\"\n"
		vm   = "\n[vm.db]\nimage = \"x\"\n"
		ct   = "\n[container.db]\nimage = \"x\"\n"
		mac1 = "52:54:00:00:00:01"
		mac2 = "52:54:00:00:00:02"
	)
	lan, dmz := BridgeName("lab", "lan"), BridgeName("lab", "dmz")
	for name, c := range map[string]struct {
		toml string
		want []NIC
	}{
		"vm with none":        {vm, nil},
		"vm with one":         {vm + "networks = [\"lan\"]\nip = \"10.50.0.9\"\n" + mac, []NIC{{Network: "lan", Bridge: lan, MAC: mac1, IP: "10.50.0.9", Tap: "vt-lab-db"}}},
		"vm on a host bridge": {vm + "bridge = \"br0\"\n" + mac, []NIC{{HostBridge: "br0", MAC: mac1, Tap: "vt-lab-db"}}},
		"vm with several": {vm + "[[vm.db.cards]]\nbridge = \"br0\"\n" + mac + "[[vm.db.cards]]\nnetwork = \"dmz\"\nip = \"10.60.0.9\"\nmac = \"" + mac2 + "\"\n",
			[]NIC{{HostBridge: "br0", MAC: mac1, Tap: "vt-lab-db"}, {Network: "dmz", Bridge: dmz, MAC: mac2, IP: "10.60.0.9", Tap: ExtraTap("lab", "db", "network dmz")}}},
		"container with none": {ct, nil},
		"container with two": {ct + "networks = [\"lan\", \"dmz\"]\nip = \"10.50.0.9\"\n" + mac,
			[]NIC{{Network: "lan", Bridge: lan, MAC: mac1, IP: "10.50.0.9", Tap: ExtraTap("lab", "db", "container network lan")},
				{Network: "dmz", Bridge: dmz, Tap: ExtraTap("lab", "db", "container network dmz")}}},
	} {
		rs := load(t, spec+c.toml)
		r := rs[slices.IndexFunc(rs, func(r Resource) bool { return r.Name == "db" })]
		if strings.HasPrefix(name, "container with two") {
			c.want[1].MAC = r.Container.NICs[1].MAC
		}
		before := r.SpecJSON()
		if got := r.Cards(); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v; want %+v", name, got, c.want)
		}
		if r.SpecJSON() != before {
			t.Errorf("%s: listing its cards changed its spec", name)
		}
	}
	if got := load(t, spec)[0].Cards(); got != nil {
		t.Errorf("a network has cards %+v", got)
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

// Who upgrades a VM changes nothing about it: not its hash, its disk's or the
// spec its unit records.
func TestUpgradeKeepsHash(t *testing.T) {
	plain := load(t, spec)[2]
	for _, v := range []string{"guest", "rebuild"} {
		got := load(t, spec+"upgrade = \""+v+"\"\n")[2]
		if got.Hash != plain.Hash || got.DiskHash != plain.DiskHash || got.SpecJSON() != plain.SpecJSON() || got.VM.GuestUpgrades != (v == "guest") {
			t.Errorf("%s: %+v", v, got)
		}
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

func TestNoCredentialsKeepsHash(t *testing.T) {
	plain := load(t, spec)[2]
	for _, extra := range []string{"\n[vm.web.inject.credentials]\n", "\n[vm.web.inject]\ncredentials = {}\n"} {
		if got := load(t, spec+extra)[2]; got.Hash != plain.Hash {
			t.Errorf("%q: hash %s; want %s", extra, got.Hash, plain.Hash)
		}
	}
}

// config's limit on an ephemeral VM's names must keep vmspawn's sockets, the
// longest of which is named in eight bytes, inside a socket address.
func TestOverlaySocketFits(t *testing.T) {
	project, vm := strings.Repeat("p", 16), strings.Repeat("v", 16)
	path := filepath.Join(OverlayDir(project, vm), MachineName(project, vm), "tpm.sock")
	if len(path) > 107 {
		t.Errorf("%d bytes: %s", len(path), path)
	}
}

func TestInstallOptionsAndHashes(t *testing.T) {
	plain := load(t, spec)[2]
	// Hosts have these recorded in their units: a change here rebuilds
	// every VM there is. Not to be updated to make a test pass.
	if plain.DiskHash != "5a2cfe612d74ab4f" {
		t.Fatalf("the disk hash of a VM installed the default way changed: %s", plain.DiskHash)
	}
	// The default said outright is the default: same VM, same disk.
	same := load(t, spec+"\n[vm.web.install]\nfilesystem = \"xfs\"\n")[2]
	if same.Hash != plain.Hash || same.DiskHash != plain.DiskHash || same.VM.Install != nil {
		t.Errorf("xfs said outright changed the VM: %+v", same)
	}
	// Anything else is another disk.
	other := load(t, spec+"\n[vm.web.install]\nkernel_args = [\"quiet\"]\n")[2]
	if other.DiskHash == plain.DiskHash {
		t.Error("a kernel argument did not change the disk's hash")
	}
}

// A network's hash is as it was before VM units last changed: a network that
// looks changed is restarted, and every VM on it with it.
func TestNetworkHashIsNotMovedByVMSchema(t *testing.T) {
	if got := load(t, spec)[1].Hash; got != hash("2", load(t, spec)[1].Network) {
		t.Errorf("network.lan hash = %s", got)
	}
	if netSchema == vmSchema {
		t.Skip("the two schemas happen to be equal")
	}
	web := load(t, spec)[2]
	if web.Hash == hash(netSchema, web.VM) {
		t.Error("a VM's hash is made with the network schema")
	}
}

// How credential commands are run can change without every VM being
// restarted for it: only a VM that has one carries that version in its hash.
func TestCredentialSchemaOnlyTouchesVMsWithCommands(t *testing.T) {
	plain := load(t, spec)[2]
	if plain.Hash != hash(vmSchema+"+c"+cardSchema, plain.VM) {
		t.Error("a VM with no credential command has the credential schema in its hash")
	}
	with := load(t, spec+"[vm.web.inject.credential_commands]\nt = [\"/bin/true\"]\n")[2]
	if with.Hash != hash(vmSchema+"+"+credSchema+"+c"+cardSchema, with.VM) {
		t.Error("a VM with a credential command lacks the credential schema in its hash")
	}
}

// Only a VM with a network card is restarted for a change to how cards are
// made.
func TestCardSchemaOnlyTouchesVMsWithCards(t *testing.T) {
	rs := load(t, "project = \"lab\"\n[vm.solo]\nimage = \"x\"\n")
	if solo := rs[len(rs)-1]; solo.Hash != hash(vmSchema, solo.VM) {
		t.Error("a VM with no card has the card schema in its hash")
	}
}

// A switch has no subnet or gateway, and only a container's card on one is
// marked, so cards on other networks keep their hashes.
func TestSwitchResources(t *testing.T) {
	rs := load(t, `project = "lab"
[network.seg]
mode = "switch"
[network.lan]
subnet = "10.9.0.0/24"
[container.c]
image = "x"
networks = ["seg", "lan"]
`)
	seg := rs[1]
	if seg.Name != "seg" || seg.Network.Subnet.IsValid() || seg.Network.Gateway.IsValid() || seg.Network.Mode != "switch" {
		t.Fatalf("seg = %+v", seg.Network)
	}
	nics := rs[2].Container.NICs
	if !nics[0].Switch || nics[1].Switch {
		t.Errorf("nics = %+v", nics)
	}
	if rs[2].Container.Isolated {
		t.Error("a container on a switch and a nat network counts as isolated")
	}
	if alone := load(t, "project = \"lab\"\n[network.seg]\nmode = \"switch\"\n[container.c]\nimage = \"x\"\nnetworks = [\"seg\"]\n"); !alone[1].Container.Isolated {
		t.Error("a container only on a switch has a way out")
	}
}

// A container whose networks give no default route has no way out, so no
// DNS servers; one on a plain nat network keeps its hash.
func TestContainerNoDefaultRoute(t *testing.T) {
	spec := func(route string) string {
		return "project = \"lab\"\n[network.lan]\nsubnet = \"10.1.0.0/24\"\n" + route + "[container.c]\nimage = \"x\"\nnetworks = [\"lan\"]\n"
	}
	off := load(t, spec("default_route = false\n"))[1]
	plain := load(t, spec(""))[1]
	on := load(t, spec("default_route = true\n"))[1]
	if !off.Container.Isolated || plain.Container.Isolated || on.Container.Isolated {
		t.Errorf("isolated: off %v, plain %v, on %v", off.Container.Isolated, plain.Container.Isolated, on.Container.Isolated)
	}
	if on.Hash != plain.Hash || off.Hash == plain.Hash {
		t.Error("only default_route = false may move a container's hash")
	}
}

// An imported disk is part of what the disk is made from, so another digest
// rebuilds it.
func TestDiskImportHash(t *testing.T) {
	vm := func(d string) Resource {
		return load(t, "project = \"lab\"\n[vm.a]\ndisk_import = \"sha256:"+strings.Repeat(d, 64)+"\"\n")[0]
	}
	a, b := vm("a"), vm("b")
	if a.VM.DiskImport == "" || a.DiskHash == b.DiskHash || a.Hash == b.Hash {
		t.Errorf("a %+v\nb %+v", a, b)
	}
}
