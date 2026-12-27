// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package unit

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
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
cpus = 2
memory = "4G"
networks = ["lan"]
tpm = true

[vm.web.inject]
hostname = "web"
root_ssh_keys = ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeKeyForTests test@example"]
console_autologin = true
reboot_on_panic = true

[vm.solo]
image = "quay.io/fedora/fedora-bootc:45"
`

func resources(t *testing.T) map[string]resource.Resource {
	t.Helper()
	c, err := config.Parse(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]resource.Resource{}
	for _, r := range resource.FromConfig(c) {
		out[r.ID()] = r
	}
	return out
}

func opts(t *testing.T) Options {
	return Options{Bin: "/usr/local/bin/spawnah", UnitDir: t.TempDir()}
}

const testTree = "/var/lib/spawnah/images/trees/0123/rootfs"

func render(r resource.Resource, o Options) File {
	if r.Kind == resource.KindContainer && r.Container.Run == nil {
		ct := *r.Container
		run, err := ct.Resolve(testTree, resource.ImageConfig{})
		if err != nil {
			panic(err)
		}
		ct.Run, r.Container = run, &ct
	}
	return Render(r, o)
}

func wantAll(t *testing.T, name, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s: missing %q in:\n%s", name, w, got)
		}
	}
}

func TestNetworkUnit(t *testing.T) {
	rs, o := resources(t), opts(t)
	lan := rs["network.lan"]
	f := render(lan, o)
	if filepath.Base(f.Path) != "spawnah-lab-net-lan.service" || filepath.Dir(f.Path) != o.UnitDir {
		t.Errorf("path = %s", f.Path)
	}
	wantAll(t, "service", f.Content,
		"Type=notify",
		"RestartMode=direct",
		"StartLimitIntervalSec=600\nStartLimitBurst=6\n\n[Service]\n",
		"RestartSec=1\nRestartSteps=5\nRestartMaxDelaySec=8\n",
		"ExecStart=/usr/local/bin/spawnah internal netd --bridge "+lan.Network.Bridge+
			" --subnet 10.50.0.0/24 --mode nat --leases /var/lib/spawnah/lab/nets/lan/leases.json"+
			" --units "+o.UnitDir+" --project lab --network lan\n",
		"[X-Spawnah]\nProject=lab\nKind=net\nName=lan\nHash="+lan.Hash+"\n")

	wantAll(t, "isolated", render(rs["network.dmz"], o).Content, "--mode isolated")

	routed := *rs["network.dmz"].Network
	routed.Mode = config.ModeRouted
	r := rs["network.dmz"]
	r.Network = &routed
	wantAll(t, "routed", render(r, o).Content, "--mode routed")
}

// oldNetwork is a network's unit as spawnah wrote it before it had systemd
// try one that fails for longer.
func oldNetwork(content string) string {
	return strings.NewReplacer("StartLimitIntervalSec=600\nStartLimitBurst=6\n", "",
		"RestartSec=1\nRestartSteps=5\nRestartMaxDelaySec=8\n", "").Replace(content)
}

// What is written again of a network's unit is what systemd alone reads: not
// what it runs, which may be a spawnah elsewhere, nor its record. The unit is
// then as good as one written now, and is not written a third time.
func TestRetext(t *testing.T) {
	rs, o := resources(t), opts(t)
	lan := rs["network.lan"]
	now := render(lan, o).Content
	old, _, _ := strings.Cut(oldNetwork(now), "Sum=")
	if !strings.Contains(old, "\nRestartMode=direct\n\n[Install]") {
		t.Fatalf("not the unit as it was:\n%s", old)
	}
	for _, was := range []string{old, old + "Sum=" + host.Sum(old) + "\n"} {
		if got, ok := Retext(was, lan); !ok || got != now {
			t.Errorf("%v, got:\n%s\nwant:\n%s", ok, got, now)
		}
	}
	other := lan
	other.Hash, other.SameAs = "later", []string{lan.Hash}
	elsewhere := strings.Replace(old, "/usr/local/bin/spawnah", "\"/opt/a b/spawnah\"", 1)
	got, ok := Retext(elsewhere, other)
	if want, _, _ := strings.Cut(strings.Replace(now, "/usr/local/bin/spawnah", "\"/opt/a b/spawnah\"", 1), "Sum="); !ok || got != want+"Sum="+host.Sum(want)+"\n" {
		t.Errorf("%v, got:\n%s", ok, got)
	}
	for name, u := range map[string]struct {
		content string
		r       resource.Resource
	}{
		"as it is written now": {now, lan},
		"written again":        {got, other},
		"by another spawnah":   {strings.Replace(now, "/usr/local/bin/spawnah", "/opt/spawnah", 1), lan},
		"a VM's":               {strings.Replace(render(rs["vm.web"], o).Content, "KillMode=mixed\n", "", 1), rs["vm.web"]},
		"with no record":       {"[Service]\nExecStart=/bin/true\n", lan},
		"that runs nothing":    {"[Service]\n\n[X-Spawnah]\nName=lan\n", lan},
		"none":                 {"", lan},
	} {
		if got, ok := Retext(u.content, u.r); ok || got != u.content {
			t.Errorf("a unit %s is written again:\n%s", name, got)
		}
	}
}

// A VM's unit gets what keeps systemd from making something in place of a data
// disk that is not there, and nothing else: not another version's way with the
// rest. It is then not written again.
func TestRetextDataDisk(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nephemeral = true\ndata = \"1G\"\n[vm.sec]\nimage = \"x\"\ndata = \"1G\"\ninject = { credentials = { \"a.b\" = \"/etc/a\" } }\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resource.FromConfig(c) {
		now := render(r, opts(t)).Content
		wants := `WantsMountsFor="/var/lib/storage/spawnah-lab-` + r.Name + `.volume"` + "\n"
		check := "ExecStartPre=/usr/local/bin/spawnah internal mounts-ready --unit spawnah-lab-vm-" + r.Name + ".service\n"
		wantAll(t, r.Name, now, wants, check)
		without := func(s string) string {
			s = strings.NewReplacer(wants, "", ",create=open", "").Replace(s)
			if r.Name == "job" {
				s = strings.Replace(s, check, "", 1)
			}
			s, _, _ = strings.Cut(s, "Sum=")
			return s + "Sum=" + host.Sum(s) + "\n"
		}
		old := without(strings.Replace(now, "KillMode=mixed\n", "KillMode=mixed\nNice=1\n", 1))
		got, ok := Retext(old, r)
		if !ok || strings.Count(got, wants) != 1 || strings.Count(got, check) != 1 || strings.Count(got, "::read-only=no,create=open ") != 1 || without(got) != old {
			t.Errorf("%s: %v\n%s", r.Name, ok, got)
		}
		if again, ok := Retext(got, r); ok || again != got {
			t.Errorf("%s is written a third time:\n%s", r.Name, again)
		}
		elsewhere := strings.ReplaceAll(old, "/usr/local/bin/spawnah", `"/opt/a b/spawnah"`)
		if got, _ := Retext(elsewhere, r); strings.Count(got, `ExecStartPre="/opt/a b/spawnah" internal mounts-ready`) != 1 {
			t.Errorf("%s, by a spawnah elsewhere:\n%s", r.Name, got)
		}
	}
}

// Every VM's unit keeps QEMU from io_uring, an older one once it is written
// again. A container's and a network's are left as they are.
func TestRetextNoIOUring(t *testing.T) {
	for id, r := range resources(t) {
		now := render(r, opts(t)).Content
		if n := strings.Count(now, NoIOUring); (n == 1) != (r.Kind == resource.KindVM) || n > 1 {
			t.Errorf("%s has it %d times:\n%s", id, n, now)
		}
		if r.Kind != resource.KindVM {
			continue
		}
		old, _, _ := strings.Cut(strings.Replace(now, NoIOUring, "", 1), "Sum=")
		old += "Sum=" + host.Sum(old) + "\n"
		if got, ok := Retext(old, r); !ok || got != now {
			t.Errorf("%s: %v\n%s", id, ok, got)
		}
		if again, ok := Retext(now, r); ok || again != now {
			t.Errorf("%s is written a third time:\n%s", id, again)
		}
	}
}

// A switch's daemon is given its bridge and nothing to serve, and a container
// on it is given a link that waits for no address.
func TestSwitchUnits(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[network.seg]
mode = "switch"
[container.c]
image = "x"
command = ["/bin/sh"]
networks = ["seg"]
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs, o := resource.FromConfig(c), opts(t)
	seg := rs[0]
	got := render(seg, o).Content
	wantAll(t, "switch", got, "ExecStart=/usr/local/bin/spawnah internal netd --bridge "+seg.Network.Bridge+" --mode switch --project "+seg.Project+" --network "+seg.Name+"\n")
	if strings.Contains(got, "--subnet") || strings.Contains(got, "--leases") {
		t.Errorf("switch unit:\n%s", got)
	}
	nic := rs[1].Container.NICs[0]
	wantAll(t, "container", render(rs[1], o).Content, "--link kind=switch,tap="+nic.Tap+",bridge="+seg.Network.Bridge+",mac="+nic.MAC)
}

func TestVMUnit(t *testing.T) {
	rs, o := resources(t), opts(t)
	web := rs["vm.web"]
	dir := "/var/lib/spawnah/lab/vms/web"

	wantAll(t, "service", render(web, o).Content,
		"Requires=spawnah-lab-net-lan.service\nAfter=spawnah-lab-net-lan.service",
		"RuntimeDirectory=spawnah/lab-web\nRuntimeDirectoryMode=0700\nTemporaryFileSystem=/var/tmp:mode=0700\n",
		"Environment=\"SYSTEMD_VMSPAWN_QEMU_EXTRA=-netdev tap,id=nic0,ifname=vt-lab-web,script=no,downscript=no -device virtio-net-pci,netdev=nic0,mac="+web.VM.MAC+",addr=0xc.0,multifunction=on\"\n",
		"ExecStart=/usr/local/bin/spawnah internal vm-run --socket /run/spawnah/lab-web/console -- "+
			"/usr/bin/systemd-vmspawn --machine=lab-web --image="+dir+"/disk.raw --cpus=2 --ram=4294967296 --console=interactive --keep-unit --tpm=yes --tpm-state="+dir+"/tpm --secure-boot=no --efi-nvram-state="+dir+"/efi-vars",
		"--load-credential=systemd.unit-dropin.serial-getty@hvc0.service:"+dir+"/creds/systemd.unit-dropin.serial-getty@hvc0.service",
		"--load-credential=sysctl.extra:"+dir+"/creds/sysctl.extra",
		"--load-credential=ssh.authorized_keys.root:"+dir+"/creds/ssh.authorized_keys.root",
		"--load-credential=system.hostname:"+dir+"/creds/system.hostname",
		"ExecStartPost=/usr/local/bin/spawnah internal tap-attach --tap vt-lab-web --bridge "+web.VM.Bridge+" --timeout 30s",
		"ExecStop=/usr/local/bin/spawnah internal vm-poweroff --machine lab-web --timeout 90s --runtime "+dir+"/run\n",
		"KillMode=mixed",
		"DiskHash="+web.DiskHash+"\n")

	// Their order is part of the unit's text, and another would restart the VM.
	var order []string
	for _, m := range regexp.MustCompile(`--load-credential=([^:]+):`).FindAllStringSubmatch(render(web, o).Content, -1) {
		order = append(order, m[1])
	}
	if want := []string{"systemd.unit-dropin.serial-getty@hvc0.service", "sysctl.extra", "ssh.authorized_keys.root", "system.hostname"}; !slices.Equal(order, want) {
		t.Errorf("credentials in the order %q, want %q", order, want)
	}

	solo := render(rs["vm.solo"], o).Content
	for _, absent := range []string{"virtio-net-pci", "Requires=", "--load-credential", "tap-attach"} {
		if strings.Contains(solo, absent) {
			t.Errorf("vm without a network or inject has %q:\n%s", absent, solo)
		}
	}
	wantAll(t, "solo", solo, "--tpm=no")
}

func TestSecureBootUnit(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys.fd")
	if err := os.WriteFile(keys, []byte("keys"), 0o600); err != nil {
		t.Fatal(err)
	}
	render := func(rest string) (resource.Resource, string) {
		t.Helper()
		c, err := config.Parse("project = \"lab\"\n[vm.a]\nimage = \"os:1\"\n"+rest, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r := resource.FromConfig(c)[0]
		return r, render(r, opts(t)).Content
	}
	dir := "/var/lib/spawnah/lab/vms/a"
	vendor, content := render("secure_boot = true\n")
	wantAll(t, "vendor keys", content,
		"--secure-boot=yes --firmware-features=enrolled-keys --efi-nvram-state="+dir+"/efi-vars-secure-boot")

	// The operator's keys: no firmware with keys of its own, and variables
	// that are kept under the sum of the file they start from.
	own, content := render("secure_boot = true\nsecure_boot_vars = \"" + keys + "\"\n")
	wantAll(t, "own keys", content,
		"--secure-boot=yes --efi-nvram-template="+keys+" --efi-nvram-state="+dir+"/efi-vars-own-"+own.VM.SecureBootVarsSum)
	if strings.Contains(content, "enrolled-keys") {
		t.Errorf("a VM with its own keys asks for firmware with the vendor's:\n%s", content)
	}
	if own.Hash == vendor.Hash {
		t.Error("the operator's keys do not change what the VM is")
	}
	if own.DiskHash != vendor.DiskHash {
		t.Error("the operator's keys change the disk")
	}
	if err := os.WriteFile(keys, []byte("other keys"), 0o600); err != nil {
		t.Fatal(err)
	}
	if other, _ := render("secure_boot = true\nsecure_boot_vars = \"" + keys + "\"\n"); other.Hash == own.Hash {
		t.Error("other keys in the file do not change what the VM is")
	}
}

func TestDependsOnUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\n"+
		"[vm.app]\nimage = \"os:1\"\nnetworks = [\"lan\"]\ndepends_on = [\"db\", \"zz\"]\n"+
		"[vm.db]\nimage = \"os:1\"\ndepends_on = [\"zz\"]\n[vm.zz]\nimage = \"os:1\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs := resource.FromConfig(c)
	var order []string
	for _, r := range rs {
		order = append(order, r.ID())
	}
	// Each after what it depends on, so `up` makes them in that order.
	if got := strings.Join(order, " "); got != "network.lan vm.zz vm.db vm.app" {
		t.Errorf("order = %s", got)
	}
	content := render(rs[3], opts(t)).Content
	wantAll(t, "app", content,
		"Requires=spawnah-lab-net-lan.service\nAfter=spawnah-lab-net-lan.service\nAfter=spawnah-lab-vm-db.service\nAfter=spawnah-lab-vm-zz.service\n\n[Service]")
	if strings.Contains(content, "Wants=") || strings.Contains(content, "Requires=spawnah-lab-vm") {
		t.Errorf("a VM is started or stopped with the ones it is ordered after:\n%s", content)
	}
	if strings.Contains(render(rs[1], opts(t)).Content, "After=") {
		t.Error("a VM that depends on nothing is ordered after something")
	}
}

func TestBIOSUnit(t *testing.T) {
	parse := func(rest string) resource.Resource {
		t.Helper()
		c, err := config.Parse("project = \"lab\"\n[vm.a]\nimage = \"os:1\"\n"+rest, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return resource.FromConfig(c)[0]
	}
	uefi, spelt, bios := parse(""), parse("firmware = \"uefi\"\n"), parse("firmware = \"bios\"\n")
	// Saying the default is not a change, and a BIOS is one to the VM and
	// not to its disk.
	if spelt.Hash != uefi.Hash {
		t.Error("firmware = \"uefi\" is another VM than leaving it out")
	}
	if bios.Hash == uefi.Hash || bios.DiskHash != uefi.DiskHash {
		t.Errorf("bios: hash %s (uefi %s), disk %s (uefi %s)", bios.Hash, uefi.Hash, bios.DiskHash, uefi.DiskHash)
	}
	content := render(bios, opts(t)).Content
	wantAll(t, "bios", content, "--tpm=no --firmware=bios")
	for _, absent := range []string{"--secure-boot", "--efi-nvram"} {
		if strings.Contains(content, absent) {
			t.Errorf("a BIOS VM has %q:\n%s", absent, content)
		}
	}
}

func TestSeveralCardsUnit(t *testing.T) {
	base := "project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\n[network.san]\nsubnet = \"10.8.0.0/24\"\n"
	parse := func(vm string) resource.Resource {
		t.Helper()
		c, err := config.Parse(base+"[vm.a]\nimage = \"os:1\"\n"+vm, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		rs := resource.FromConfig(c)
		return rs[len(rs)-1]
	}
	one := parse("networks = [\"lan\"]\n")
	r := parse("networks = [\"lan\", \"san\"]\nbridge = \"br0\"\n")
	// The first card's MAC is the same as with no bridge but for this
	// host's part, which a VM on a bridge of the host's has.
	if r.VM.Network != "lan" || one.VM.Network != "lan" || r.VM.HostBridge != "" || len(r.VM.NICs) != 2 {
		t.Fatalf("vm = %+v", r.VM)
	}
	san, br := r.VM.NICs[0], r.VM.NICs[1]
	if len(san.Tap) > 15 || len(br.Tap) > 15 || san.Tap == br.Tap {
		t.Errorf("taps %q and %q", san.Tap, br.Tap)
	}
	content := render(r, opts(t)).Content
	wantAll(t, "several cards", content,
		"Requires=spawnah-lab-net-lan.service\nAfter=spawnah-lab-net-lan.service\nRequires=spawnah-lab-net-san.service\nAfter=spawnah-lab-net-san.service\nAfter=network-online.target\nWants=network-online.target\n",
		"Environment=\"SYSTEMD_VMSPAWN_QEMU_EXTRA=-netdev tap,id=nic0,ifname=vt-lab-a,script=no,downscript=no -device virtio-net-pci,netdev=nic0,mac="+r.VM.MAC+",addr=0xc.0,multifunction=on"+
			" -netdev tap,id=nic1,ifname="+san.Tap+",script=no,downscript=no -device virtio-net-pci,netdev=nic1,mac="+san.MAC+",addr=0xc.1"+
			" -netdev tap,id=nic2,ifname="+br.Tap+",script=no,downscript=no -device virtio-net-pci,netdev=nic2,mac="+br.MAC+",addr=0xc.2\"\n",
		"ExecStartPost=/usr/local/bin/spawnah internal tap-attach --tap "+san.Tap+" --bridge "+san.Bridge+" --timeout 30s\n"+
			"ExecStartPost=/usr/local/bin/spawnah internal tap-attach --tap "+br.Tap+" --bridge br0 --timeout 30s\n"+
			"ExecStartPost=/usr/local/bin/spawnah internal tap-attach --tap vt-lab-a --bridge "+r.VM.Bridge+" --timeout 30s\n")
	// A VM whose starts are slowed hears of every attach that fails, and is
	// told it is attached once all of them are.
	slowed := render(parse("networks = [\"lan\", \"san\"]\nbridge = \"br0\"\nephemeral = true\nhealthy_status = \"ok\"\n"), opts(t)).Content
	note := "--trouble " + resource.TroubleFile("lab", "a")
	wantAll(t, "slowed", slowed,
		"--bridge "+san.Bridge+" --timeout 30s "+note+"\n",
		"--bridge br0 --timeout 30s "+note+"\n",
		"--tap vt-lab-a --bridge "+r.VM.Bridge+" --timeout 30s "+note+" --done /run/spawnah/lab-a/attached\n")
	if strings.Count(slowed, "--done") != 1 {
		t.Errorf("more than one attach says the VM is attached:\n%s", slowed)
	}
	// A VM with one card has it alone at its address, and its spec is what
	// it was before a VM could have more.
	if c := render(one, opts(t)).Content; !strings.Contains(c, "mac="+one.VM.MAC+",addr=0xc.0,multifunction=on\"") || strings.Contains(c, "nic1") || strings.Contains(one.SpecJSON(), "nics") {
		t.Errorf("a VM with one card:\n%s", c)
	}
}

// Cards as listed: two of the host's bridges, one first, and a network card
// with its own address.
func TestCardListUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\n[vm.a]\nimage = \"os:1\"\n"+
		"[[vm.a.cards]]\nbridge = \"br0\"\nmac = \"52:54:00:65:86:61\"\n"+
		"[[vm.a.cards]]\nbridge = \"br1\"\nmac = \"52:54:00:65:86:62\"\n"+
		"[[vm.a.cards]]\nnetwork = \"lan\"\nmac = \"52:54:00:65:86:63\"\nip = \"10.9.0.20\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs := resource.FromConfig(c)
	r := rs[len(rs)-1]
	if r.VM.HostBridge != "br0" || r.VM.MAC != "52:54:00:65:86:61" || r.VM.Network != "" || len(r.VM.NICs) != 2 {
		t.Fatalf("vm = %+v", r.VM)
	}
	br1, lan := r.VM.NICs[0], r.VM.NICs[1]
	if br1.HostBridge != "br1" || br1.MAC != "52:54:00:65:86:62" || lan.Network != "lan" || lan.MAC != "52:54:00:65:86:63" || lan.IP != "10.9.0.20" {
		t.Fatalf("nics = %+v", r.VM.NICs)
	}
	wantAll(t, "card list", render(r, opts(t)).Content,
		"Requires=spawnah-lab-net-lan.service\nAfter=spawnah-lab-net-lan.service\nAfter=network-online.target\n",
		"mac=52:54:00:65:86:61,addr=0xc.0,multifunction=on ",
		"-netdev tap,id=nic1,ifname="+br1.Tap+",script=no,downscript=no -device virtio-net-pci,netdev=nic1,mac=52:54:00:65:86:62,addr=0xc.1 "+
			"-netdev tap,id=nic2,ifname="+lan.Tap+",script=no,downscript=no -device virtio-net-pci,netdev=nic2,mac=52:54:00:65:86:63,addr=0xc.2\"\n",
		"tap-attach --tap "+br1.Tap+" --bridge br1 --timeout 30s\n",
		"tap-attach --tap "+lan.Tap+" --bridge "+lan.Bridge+" --timeout 30s\n",
		"tap-attach --tap vt-lab-a --bridge br0 --timeout 30s\n")
}

func TestContainerUnit(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[vm.web]
image = "os:1"
depends_on = ["mqtt"]
[container.mqtt]
image = "docker.io/library/eclipse-mosquitto:2"
command = ["/usr/sbin/mosquitto", "-c", "/etc/m.conf"]
binds = ["/etc/m.conf:/etc/m.conf:ro", "/var/lib/mqtt:/data"]
env = { GREETING = "hello world" }
workdir = "/data"
user = "mqtt"
capabilities = ["CAP_NET_RAW", "CAP_NET_ADMIN"]
memory = "256M"
cpus = 0.5
restart = "on-failure"
[container.mqtt.credentials]
token = "/etc/spawnah/token.cred"
plain = "/etc/spawnah/plain"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs := resource.FromConfig(c)
	if len(rs) != 2 || rs[0].ID() != "container.mqtt" || rs[1].ID() != "vm.web" {
		t.Fatalf("resources = %v, %v", rs[0].ID(), rs[1].ID())
	}
	f := render(rs[0], opts(t))
	if !strings.HasSuffix(f.Path, "/spawnah-lab-ct-mqtt.service") {
		t.Errorf("path = %s", f.Path)
	}
	wantAll(t, "container", f.Content,
		"After=network-online.target\nWants=network-online.target\n",
		"Type=notify\nDelegate=yes\nKillMode=mixed\n",
		"LoadCredentialEncrypted=token:/etc/spawnah/token.cred\n",
		"MemoryMax=268435456\nCPUQuota=50%\n",
		"ExecStart=/usr/bin/systemd-nspawn --quiet --keep-unit --machine=lab-mqtt --directory="+testTree+" --volatile=overlay "+
			"--private-users=pick --private-users-ownership=map --as-pid2 --kill-signal=SIGRTMIN+3 --restrict-address-families= --resolv-conf=copy-host "+
			"--uid=mqtt --chdir=/data \"--setenv=GREETING=hello world\" --bind-ro=/etc/m.conf:/etc/m.conf --bind=/var/lib/mqtt:/data:idmap "+
			"--capability=CAP_NET_RAW,CAP_NET_ADMIN --load-credential=plain:/etc/spawnah/plain --load-credential=token:%d/token "+
			"-- /usr/sbin/mosquitto -c /etc/m.conf\n",
		"\nExecStopPost=-/usr/bin/systemd-nspawn --quiet --cleanup --machine=lab-mqtt --directory="+testTree+"\n",
		"Restart=on-failure\nRestartSec=1\nRestartSteps=10\nRestartMaxDelaySec=300\n",
		"Kind=ct\nName=mqtt\n")
	if strings.Contains(f.Content, "ct-net-down") {
		t.Error("a container with no network of its own runs ct-net-down")
	}
	// A VM that depends on a container is ordered after its unit.
	wantAll(t, "vm", render(rs[1], opts(t)).Content, "After=spawnah-lab-ct-mqtt.service\n")
	// A name that changes kind is a change to what depends on it.
	c2, err := config.Parse("project = \"lab\"\n[vm.web]\nimage = \"os:1\"\ndepends_on = [\"mqtt\"]\n[vm.mqtt]\nimage = \"os:1\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resource.FromConfig(c2) {
		if r.Name == "web" && r.Hash == rs[1].Hash {
			t.Error("web keeps its hash when what it depends on becomes a VM")
		}
	}
}

func TestContainerOnNetworksUnit(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[network.lan]
subnet = "10.9.0.0/24"
[network.san]
subnet = "10.8.0.0/24"
[container.web]
image = "x"
command = ["/bin/httpd"]
networks = ["lan", "san"]
ip = "10.9.0.50"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs := resource.FromConfig(c)
	ct := rs[len(rs)-1]
	if len(ct.Container.NICs) != 2 {
		t.Fatalf("nics = %+v", ct.Container.NICs)
	}
	lan, san := ct.Container.NICs[0], ct.Container.NICs[1]
	if lan.Tap == san.Tap || !strings.HasPrefix(lan.Tap, "vt-") || len(lan.Tap) > 15 || lan.MAC == san.MAC {
		t.Errorf("nics = %+v", ct.Container.NICs)
	}
	links := "--netns spawnah-lab-web --link kind=network,tap=" + lan.Tap + ",bridge=" + lan.Bridge + ",mac=" + lan.MAC +
		",ip=10.9.0.50 --link kind=network,tap=" + san.Tap + ",bridge=" + san.Bridge + ",mac=" + san.MAC
	o := opts(t)
	wantAll(t, "container", render(ct, o).Content,
		"Requires=spawnah-lab-net-lan.service\nAfter=spawnah-lab-net-lan.service\n",
		"Requires=spawnah-lab-net-san.service\nAfter=spawnah-lab-net-san.service\n",
		"ExecStartPre="+o.Bin+" internal ct-net-up "+links+"\n",
		"--kill-signal=SIGRTMIN+3 --restrict-address-families= --network-namespace-path=/run/netns/spawnah-lab-web --resolv-conf=copy-uplink --chdir=/ -- /bin/httpd\n",
		"ExecStartPost=-"+o.Bin+" internal ct-ready --project lab --name web --main-pid ${MAINPID}\n",
		"ExecStopPost="+o.Bin+" internal ct-net-down --netns spawnah-lab-web\n")
	// One on a NIC of the host's, beside the spec's network.
	c2, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\n[container.web]\nimage = \"x\"\n"+
		"command = [\"/bin/httpd\"]\nnetworks = [\"lan\"]\nmacvlan = \"eno1\"\naddress = \"192.168.1.50/24\"\ngateway = \"192.168.1.1\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs2 := resource.FromConfig(c2)
	hl := rs2[len(rs2)-1].Container.HostLink
	if hl == nil || hl.Kind != "macvlan" || hl.MAC == "" || hl.Tap != "" {
		t.Fatalf("host link = %+v", hl)
	}
	wantAll(t, "container on a macvlan", render(rs2[len(rs2)-1], o).Content,
		" --link kind=macvlan,parent=eno1,mac="+hl.MAC+",address=192.168.1.50/24,gateway=192.168.1.1\n")
	if c, err := config.Parse("project = \"lab\"\n[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\n", t.TempDir()); err != nil {
		t.Fatal(err)
	} else if got := render(resource.FromConfig(c)[0], o).Content; strings.Contains(got, "ct-net-up") || strings.Contains(got, "network-namespace") {
		t.Errorf("container on the host's network:\n%s", got)
	}
}

func TestMetadataRoundTrip(t *testing.T) {
	rs, o := resources(t), opts(t)
	for _, r := range rs {
		f := render(r, o)
		if err := os.WriteFile(f.Path, []byte(f.Content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	found, err := host.Discover(o.UnitDir, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != len(rs) {
		t.Fatalf("discovered %d of %d", len(found), len(rs))
	}
	for _, e := range found {
		r := rs[e.ID()]
		if e.Hash != r.Hash || e.DiskHash != r.DiskHash || e.Project != "lab" {
			t.Errorf("%s: discovered %+v, rendered hash %s disk %s", e.ID(), e, r.Hash, r.DiskHash)
		}
	}
}

func TestQuoteArgs(t *testing.T) {
	cases := map[string]string{
		"plain":      "plain",
		"two words":  `"two words"`,
		"":           `""`,
		"100%":       "100%%",
		"$HOME":      "$$HOME",
		`say "hi"`:   `"say \"hi\""`,
		`back\slash`: `"back\\slash"`,
		"a\tb":       "\"a\tb\"",
	}
	for in, want := range cases {
		if got := quoteArgs(in); got != want {
			t.Errorf("quoteArgs(%q) = %s; want %s", in, got, want)
		}
	}
}

func TestSpecCredentials(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b token", "a"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := config.Parse(`project = "lab"
[vm.web]
image = "x"
[vm.web.inject.credentials]
"runner.token" = "b token"
"app.key" = "a"
`, dir)
	if err != nil {
		t.Fatal(err)
	}
	r := resource.FromConfig(c)[0]
	content := render(r, opts(t)).Content
	first := "--load-credential=app.key:" + filepath.Join(dir, "a")
	second := `"--load-credential=runner.token:` + filepath.Join(dir, "b token") + `"`
	i, j := strings.Index(content, first), strings.Index(content, second)
	if i < 0 || j < i {
		t.Errorf("want %s then %s in:\n%s", first, second, content)
	}
	if strings.Contains(content, "SECRET") {
		t.Errorf("a credential's value is in the unit:\n%s", content)
	}
}

// config refuses the credentials spawnah sets itself by a list of its own,
// since it cannot import this package.
func TestOwnCredentialsRefused(t *testing.T) {
	for _, name := range []string{CredSSHKeys, CredHostname, CredConsole, CredSysctl} {
		_, err := config.Parse("project = \"lab\"\n[vm.web]\nimage = \"x\"\n[vm.web.inject.credentials]\n\""+name+"\" = \"/etc/hostname\"\n", t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "spawnah sets this one itself") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestEphemeralVMUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nephemeral = true\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := render(resource.FromConfig(c)[0], opts(t)).Content
	overlay := "/var/lib/spawnah/lab/vms/job/run"
	wantAll(t, "ephemeral", content,
		"vm-run --socket /run/spawnah/lab-job/console --runtime "+overlay+" --next /var/lib/spawnah/lab/vms/job/disk.next -- /usr/bin/systemd-vmspawn",
		" --ephemeral ",
		"vm-poweroff --machine lab-job --timeout 90s --runtime "+overlay+"\n",
		"Restart=always\n")

	if strings.Contains(content, "RuntimeMaxSec") {
		t.Errorf("a VM with no max_uptime has a limit:\n%s", content)
	}
	c, err = config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nephemeral = true\nmax_uptime = \"7h\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "max_uptime", render(resource.FromConfig(c)[0], opts(t)).Content, "Restart=always\nRuntimeMaxSec=25200\n")

	c, err = config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nephemeral = true\nhealthy_status = \"runner registered\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "healthy_status", render(resource.FromConfig(c)[0], opts(t)).Content,
		"ExecStartPre=/usr/local/bin/spawnah internal cred-wait --state /var/lib/spawnah/lab/vms/job/trouble.json\n",
		` --next /var/lib/spawnah/lab/vms/job/disk.next --healthy "runner registered" --trouble /var/lib/spawnah/lab/vms/job/trouble.json --stopping /run/spawnah/lab-job/stopping -- `,
		" --mark /run/spawnah/lab-job/stopping\n",
		"Restart=always\nRestartSec=5\nTimeoutStartSec=400\n")

	plain := render(resources(t)["vm.solo"], opts(t)).Content
	for _, absent := range []string{"--ephemeral", "console --runtime", "Restart=always"} {
		if strings.Contains(plain, absent) {
			t.Errorf("a VM that is not ephemeral has %q:\n%s", absent, plain)
		}
	}
	wantAll(t, "plain", plain, "Restart=on-failure\n")
}

// The hashes of ephemeral VMs are those of v0.19.22, before vm-run gave them the
// device a guest reports a kernel panic to, and so are their units but for
// NoIOUring, which Retext adds: an upgrade restarts none.
func TestEphemeralVMUnitIsUnchanged(t *testing.T) {
	for name, want := range map[string]struct{ rest, hash, unit string }{
		"plain": {"", "4cf83e576b929540", "c8e479897fb38cb73d4240da9f66e602eb7af5dea4337af7eed220ca507e762e"},
		"cards": {`
bridge = "br0"
mac = "52:54:00:00:00:11"
smbios = { product = "a b" }
`, "f992c89460832c50", "213e6b7e1a5d7d3f1d453d93d8339496221440a15d74db73b7d83f101ce56805"},
	} {
		c, err := config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nephemeral = true\n"+want.rest, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r := resource.FromConfig(c)[0]
		content := render(r, opts(t)).Content
		if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content))); r.Hash != want.hash || sum != want.unit {
			t.Errorf("%s: hash %s, unit's sum %s; want %s and %s:\n%s", name, r.Hash, sum, want.hash, want.unit, content)
		}
	}
}

func TestDataDiskUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\ndata = \"1G\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Never made by systemd in place of one that is not there, and waited for
	// if what holds it is late.
	wantAll(t, "data", render(resource.FromConfig(c)[0], opts(t)).Content,
		" --bind-volume=fs:spawnah-lab-job::read-only=no,create=open ",
		`WantsMountsFor="/var/lib/storage/spawnah-lab-job.volume"`+"\n",
		"\nExecStartPre=/usr/local/bin/spawnah internal mounts-ready --unit spawnah-lab-vm-job.service\n")
	if plain := render(resources(t)["vm.solo"], opts(t)).Content; strings.Contains(plain, "--bind-volume") || strings.Contains(plain, "MountsFor") {
		t.Errorf("a VM with no data disk has one:\n%s", plain)
	}
}

func TestCredentialCommandUnit(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[vm.job]
image = "x"
[vm.job.inject.credential_commands]
"runner.token" = ["/usr/local/bin/mint", "--scope", "a b", "50%"]
"z.other" = ["/usr/local/bin/other"]
[vm.job.inject.credential_env]
HOME = "/var/lib/mint home"
GH_CONFIG_DIR = "/etc/gh"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := render(resource.FromConfig(c)[0], opts(t)).Content
	wantAll(t, "command", content,
		`ExecStartPre=/usr/local/bin/spawnah internal cred-run --env GH_CONFIG_DIR=/etc/gh --env "HOME=/var/lib/mint home" --state /var/lib/spawnah/lab/vms/job/trouble.json --name runner.token --out /run/spawnah/lab-job/cred-runner.token -- /usr/local/bin/mint --scope "a b" 50%%`+"\n",
		`ExecStartPre=/usr/local/bin/spawnah internal cred-run --env GH_CONFIG_DIR=/etc/gh --env "HOME=/var/lib/mint home" --state /var/lib/spawnah/lab/vms/job/trouble.json --name z.other --out /run/spawnah/lab-job/cred-z.other -- /usr/local/bin/other`+"\n",
		"TemporaryFileSystem=/var/tmp:mode=0700\nExecStartPre=/usr/local/bin/spawnah internal cred-wait --state /var/lib/spawnah/lab/vms/job/trouble.json\nExecStartPre=/usr/local/bin/spawnah internal cred-run ",
		"vm-run --socket /run/spawnah/lab-job/console --trouble /var/lib/spawnah/lab/vms/job/trouble.json --stopping /run/spawnah/lab-job/stopping -- ",
		"vm-poweroff --machine lab-job --timeout 90s --runtime /var/lib/spawnah/lab/vms/job/run --mark /run/spawnah/lab-job/stopping\n",
		" --load-credential=runner.token:/run/spawnah/lab-job/cred-runner.token",
		"Restart=on-failure\nRestartSec=5\nTimeoutStartSec=400\n")
	// Nothing gives the unit up: trouble is slowed down by cred-wait instead.
	if strings.Contains(content, "StartLimit") {
		t.Errorf("the unit has a start limit of its own:\n%s", content)
	}
	if strings.Index(content, "ExecStartPre=") > strings.Index(content, "ExecStart=") {
		t.Errorf("the command runs after the VM starts:\n%s", content)
	}
}

func TestHostBridgeUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nbridge = \"br0\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := resource.FromConfig(c)[0]
	content := render(r, opts(t)).Content
	wantAll(t, "host bridge", content,
		"After=network-online.target\nWants=network-online.target\n",
		"ifname=vt-lab-job,script=no,downscript=no -device virtio-net-pci,netdev=nic0,mac="+r.VM.MAC+",addr=0xc.0,multifunction=on\"\n",
		"ExecStartPost=/usr/local/bin/spawnah internal tap-attach --tap vt-lab-job --bridge br0 --timeout 30s\n")
	// No unit of spawnah's stands behind the bridge.
	if strings.Contains(content, "Requires=") {
		t.Errorf("a VM on the host's bridge requires a unit:\n%s", content)
	}
}

// Attaching a VM with credential commands reports to its trouble note.
func TestCredentialCommandUnitOnANetwork(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[network.lan]
subnet = "10.50.0.0/24"
[vm.job]
image = "x"
networks = ["lan"]
[vm.job.inject.credential_commands]
t = ["/usr/local/bin/mint"]
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var job resource.Resource
	for _, r := range resource.FromConfig(c) {
		if r.Kind == resource.KindVM {
			job = r
		}
	}
	content := render(job, opts(t)).Content
	note := "/var/lib/spawnah/lab/vms/job/trouble.json"
	wantAll(t, "networked", content,
		"--trouble "+note+" --stopping /run/spawnah/lab-job/stopping --await /run/spawnah/lab-job/attached -- /usr/bin/systemd-vmspawn",
		"--timeout 30s --trouble "+note+" --done /run/spawnah/lab-job/attached\n")
	plain := render(resources(t)["vm.web"], opts(t)).Content
	for _, absent := range []string{"--trouble", "--await", "--done", "--mark", "--stopping", "cred-wait", "TimeoutStartSec"} {
		if strings.Contains(plain, absent) {
			t.Errorf("a VM with no credential command has %q:\n%s", absent, plain)
		}
	}
}

// Only a network that asks for it has its guests kept apart, so no other
// network's unit changes.
func TestIsolateGuestsUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\nisolate_guests = true\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "guests kept apart", render(resource.FromConfig(c)[0], opts(t)).Content, " --network lan --isolate-guests\n", `"isolate_guests":true`)
	if plain := render(resources(t)["network.lan"], opts(t)).Content; strings.Contains(plain, "isolate") {
		t.Errorf("a network that did not ask has it:\n%s", plain)
	}
}

// What a network blocks reaches netd and its hash; one with nothing blocked
// keeps its unit and hash.
func TestBlockUnit(t *testing.T) {
	network := func(rest string) resource.Resource {
		c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n"+rest, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return resource.FromConfig(c)[0]
	}
	plain, blocks := network(""), network("block = [\"private\", \"host\"]\n")
	wantAll(t, "blocking", render(blocks, opts(t)).Content, " --network lan --block host,private\n", `"block":["host","private"]`)
	if other := network("block = [\"host\", \"private\"]\n"); other.Hash != blocks.Hash || blocks.Hash == plain.Hash {
		t.Errorf("hashes: %s, in another order %s, with nothing blocked %s", blocks.Hash, other.Hash, plain.Hash)
	}
	if got := render(plain, opts(t)).Content; strings.Contains(got, "block") || network("block = []\n").Hash != plain.Hash {
		t.Errorf("a network that blocks nothing:\n%s", got)
	}
}

// default_route = false reaches netd; a network that did not ask keeps its
// unit and hash.
func TestNoDefaultRouteUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\ndefault_route = false\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := resource.FromConfig(c)[0]
	wantAll(t, "no default route", render(r, opts(t)).Content, " --network lan --no-default-route\n", `"no_default_route":true`)
	plain := resources(t)["network.lan"]
	if strings.Contains(render(plain, opts(t)).Content, "default-route") || r.Hash == plain.Hash {
		t.Errorf("a network that did not ask has it, or the hash did not move")
	}
	c, err = config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\ndefault_route = true\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := resource.FromConfig(c)[0].Hash; got != plain.Hash {
		t.Errorf("default_route = true moved the hash")
	}
}

// A VM whose console is kept has it copied to the journal, with no limit on
// how fast; no other VM's unit changes.
func TestLogConsoleUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[vm.job]\nimage = \"x\"\nlog_console = true\nephemeral = true\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "console kept", render(resource.FromConfig(c)[0], opts(t)).Content,
		"vm-run --socket /run/spawnah/lab-job/console --runtime /var/lib/spawnah/lab/vms/job/run --next /var/lib/spawnah/lab/vms/job/disk.next --log-console -- ",
		"Restart=always\nLogRateLimitIntervalSec=0\n")
	if plain := render(resources(t)["vm.solo"], opts(t)).Content; strings.Contains(plain, "log-console") || strings.Contains(plain, "LogRateLimit") {
		t.Errorf("a VM that did not ask has it:\n%s", plain)
	}
}

// Encrypted files are decrypted by systemd for the commands and for vmspawn to
// load.
func TestEncryptedCredentialsUnit(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[vm.job]
image = "x"
[vm.job.inject.secrets]
"gh.pat" = "/etc/spawnah/gh-pat.cred"
[vm.job.inject.credentials]
"app.key" = "/etc/spawnah/app-key.cred"
"app.plain" = "/etc/spawnah/plain"
[vm.job.inject.credential_commands]
"runner.token" = ["/usr/local/bin/mint"]
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := render(resource.FromConfig(c)[0], opts(t)).Content
	wantAll(t, "encrypted", content,
		"LoadCredentialEncrypted=gh.pat:/etc/spawnah/gh-pat.cred\nLoadCredentialEncrypted=app.key:/etc/spawnah/app-key.cred\n",
		" --load-credential=app.key:%d/app.key --load-credential=app.plain:/etc/spawnah/plain ")
	// The host's secret is the commands', not the guest's.
	if strings.Contains(content, "--load-credential=gh.pat") || strings.Contains(content, "\x00") {
		t.Errorf("the host's secret is passed to the guest, or a placeholder is left:\n%s", content)
	}
}

func TestRestartPolicy(t *testing.T) {
	for in, want := range map[string]string{"": "Restart=on-failure\n", "restart = \"on-failure\"\n": "Restart=on-failure\n",
		"restart = \"always\"\n": "Restart=always\n", "restart = \"never\"\n": "Restart=no\n"} {
		c, err := config.Parse("project = \"lab\"\n[vm.a]\nimage = \"os:1\"\n"+in, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r := resource.FromConfig(c)[0]
		wantAll(t, in, render(r, opts(t)).Content, want)
		if (in == "" || strings.Contains(in, "on-failure")) && strings.Contains(r.SpecJSON(), "restart") {
			t.Errorf("%q: the default is part of what the VM is", in)
		}
	}
	for in, want := range map[string]string{
		"restart = \"sometimes\"\n":               "want on-failure, always or never",
		"restart = \"never\"\nephemeral = true\n": "an ephemeral VM is always started again",
	} {
		if _, err := config.Parse("project = \"lab\"\n[vm.a]\nimage = \"os:1\"\n"+in, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

func TestContainerNetworkDetails(t *testing.T) {
	parse := func(spec string) []resource.Resource {
		t.Helper()
		c, err := config.Parse("project = \"lab\"\n[network.iso]\nsubnet = \"10.9.0.0/24\"\nmode = \"isolated\"\n"+
			"[network.out]\nsubnet = \"10.8.0.0/24\"\n"+spec, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return resource.FromConfig(c)
	}
	ct := "[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\n"
	none := parse(ct)
	iso := parse(ct + "networks = [\"iso\"]\n")
	both := parse(ct + "networks = [\"iso\", \"out\"]\n")
	o := opts(t)
	// A container on isolated networks only gets no DNS servers.
	wantAll(t, "isolated", render(iso[2], o).Content, "--resolv-conf=off")
	wantAll(t, "with a way out", render(both[2], o).Content, "--resolv-conf=copy-uplink")
	// A container joining or leaving a network changes nothing of it; a unit
	// written when the first one restarted it is the same network.
	if none[0].Hash != iso[0].Hash || none[1].Hash != both[1].Hash {
		t.Error("a network's hash follows the containers on it")
	}
	if len(iso[0].SameAs) != 1 || iso[0].SameAs[0] == iso[0].Hash {
		t.Errorf("SameAs = %v, want the hash a network with a container had", iso[0].SameAs)
	}
}

// inject.files reach the guest as one credential, which vm-run writes from
// the files at each start: the unit names the files, never what is in them.
func TestInjectFilesUnit(t *testing.T) {
	dir := t.TempDir()
	c, err := config.Parse("project = \"lab\"\n[vm.web]\nimage = \"x\"\n[vm.web.inject]\nfiles = { \"/etc/motd\" = \"motd\", \"/etc/a\" = \"a\" }\n", dir)
	if err != nil {
		t.Fatal(err)
	}
	r := resource.FromConfig(c)[0]
	content := render(r, opts(t)).Content
	for _, want := range []string{
		"--load-credential=" + CredTmpfiles + ":",
		"--tmpfiles " + filepath.Join(resource.VMDir("lab", "web"), "creds", CredTmpfiles) + " --file /etc/a=" + filepath.Join(dir, "a") + " --file /etc/motd=" + filepath.Join(dir, "motd"),
	} {
		if !strings.Contains(content, want) {
			t.Errorf("no %q in:\n%s", want, content)
		}
	}
}

// Each file is a line that writes it with its mode; an empty one has nothing to
// decode; the total is bounded.
func TestTmpfilesLines(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	got, err := TmpfilesLines(map[string]string{
		"/etc/motd":    write("motd", "hi\n", 0o640),
		"/etc/empty":   write("empty", "", 0o644),
		"/usr/local/x": write("x", "x", 0o755|os.ModeSetuid),
	})
	want := "f+ /etc/empty 0644 root root -\nf+~ /etc/motd 0640 root root - aGkK\nf+~ /usr/local/x 4755 root root - eA==\n"
	if err != nil || got != want {
		t.Errorf("got %q, %v\nwant %q", got, err, want)
	}
	if _, err := TmpfilesLines(map[string]string{"/etc/big": write("big", strings.Repeat("x", 28<<10), 0o644)}); err == nil || !strings.Contains(err.Error(), "room for") {
		t.Errorf("big: %v", err)
	}
	if _, err := TmpfilesLines(map[string]string{"/etc/gone": filepath.Join(dir, "gone")}); err == nil || !strings.Contains(err.Error(), "/etc/gone") {
		t.Errorf("gone: %v", err)
	}
	if _, err := TmpfilesLines(map[string]string{"/etc/dir": dir}); err == nil || !strings.Contains(err.Error(), "is not a file") {
		t.Errorf("a directory: %v", err)
	}
}

// Eight cards to a PCI device number, each multifunction from its first.
func TestCardAddr(t *testing.T) {
	for i, want := range map[int]string{
		0: "addr=0xc.0,multifunction=on", 1: "addr=0xc.1", 7: "addr=0xc.7",
		8: "addr=0xd.0,multifunction=on", 16: "addr=0xe.0,multifunction=on", 19: "addr=0xe.3",
	} {
		if got := CardAddr(i); got != want {
			t.Errorf("card %d: %s, not %s", i, got, want)
		}
	}
}

// A VM with display "vnc" gets a graphics card and a VNC socket beside its
// console, on its own or after its cards; no other VM's unit changes.
func TestDisplayUnit(t *testing.T) {
	card := "virtio-vga"
	if runtime.GOARCH == "arm64" {
		card = "virtio-gpu-pci"
	}
	vnc := "-device " + card + ",addr=0xb -device virtio-keyboard-pci,addr=0xa.0,multifunction=on -device virtio-tablet-pci,addr=0xa.1 -vnc unix:/run/spawnah/lab-desk/vnc"
	c, err := config.Parse("project = \"lab\"\n[vm.desk]\nimage = \"x\"\ndisplay = \"vnc\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "display alone", render(resource.FromConfig(c)[0], opts(t)).Content,
		"Environment=\"SYSTEMD_VMSPAWN_QEMU_EXTRA="+vnc+"\"\n")
	c, err = config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.desk]\nimage = \"x\"\nnetworks = [\"lan\"]\ndisplay = \"vnc\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resource.FromConfig(c) {
		if r.Kind == resource.KindVM {
			wantAll(t, "display with a card", render(r, opts(t)).Content,
				"-device virtio-net-pci,netdev=nic0,", " "+vnc+"\"\n")
		}
	}
	if plain := render(resources(t)["vm.solo"], opts(t)).Content; strings.Contains(plain, "-vnc") {
		t.Errorf("a VM that did not ask has it:\n%s", plain)
	}
	if VNCSocket("lab-desk") != "/run/spawnah/lab-desk/vnc" {
		t.Error(VNCSocket("lab-desk"))
	}
}

// A VM that boots a UKI has no disk: vmspawn is given the UKI and an empty
// root, and a serial console where asked, its autologin following it.
func TestUKIUnit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "appliance.efi"), []byte("MZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse("project = \"lab\"\n[vm.appliance]\nuki = \"appliance.efi\"\nconsole = \"serial\"\ndata = \"1G\"\n[vm.appliance.inject]\nconsole_autologin = true\n", dir)
	if err != nil {
		t.Fatal(err)
	}
	content := render(resource.FromConfig(c)[0], opts(t)).Content
	wantAll(t, "uki", content,
		"/usr/bin/systemd-vmspawn --machine=lab-appliance --linux="+filepath.Join(dir, "appliance.efi")+" --directory=/var/lib/spawnah/lab/vms/appliance/root --cpus=1",
		" --console=interactive --keep-unit --console-transport=serial ",
		"--bind-volume=fs:spawnah-lab-appliance::read-only=no,create=open",
		"--load-credential="+CredSerialConsole+":")
	if strings.Contains(content, "--image=") || strings.Contains(content, "serial-getty@hvc0") {
		t.Errorf("a disk or the virtio console:\n%s", content)
	}
	if plain := render(resources(t)["vm.solo"], opts(t)).Content; strings.Contains(plain, "--console-transport") || strings.Contains(plain, "--linux") {
		t.Errorf("a VM that did not ask has it:\n%s", plain)
	}
}

// A first card's tap is named after the machine while that fits, and is a
// sum, within an interface name's 15 characters, when it does not.
func TestTapName(t *testing.T) {
	if got := TapName("lab-web"); got != "vt-lab-web" {
		t.Errorf("short: %s", got)
	}
	if got := TapName("lab-database1"); len(got) > 15 || got == "vt-lab-database1" {
		t.Errorf("12 characters: %s", got)
	}
	long, other := TapName("staging-database-west"), TapName("staging-database-east")
	if len(long) != 13 || !strings.HasPrefix(long, "vt-") || long == other || long != TapName("staging-database-west") {
		t.Errorf("long: %s %s", long, other)
	}
}

// A VM with smbios has its one argument quoted for vmspawn, with systemd's
// specifiers escaped; a change is a new hash, and no other VM's unit changes.
func TestSMBIOSUnit(t *testing.T) {
	parse := func(rest string) resource.Resource {
		c, err := config.Parse("project = \"lab\"\n[vm.a]\nimage = \"x\"\n"+rest, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return resource.FromConfig(c)[0]
	}
	one := parse("[vm.a.smbios]\nserial = \"50%n\"\nmanufacturer = \"Example Ltd.\"\n" +
		"product = \"P\"\nversion = \"V\"\nsku = \"S\"\nfamily = \"F\"\n")
	wantAll(t, "smbios", render(one, opts(t)).Content,
		"Environment=\"SYSTEMD_VMSPAWN_QEMU_EXTRA=-smbios 'type=1,manufacturer=Example Ltd.,product=P,version=V,serial=50%%n,sku=S,family=F'\"\n")
	two, none, empty := parse("[vm.a.smbios]\nserial = \"2\"\n"), parse(""), parse("[vm.a.smbios]\n")
	if one.Hash == two.Hash || one.Hash == none.Hash || one.DiskHash != none.DiskHash {
		t.Error("a new identity must be a restart, on the same disk")
	}
	// Nor may its record name the key: that would be a new hash, and a
	// restart, for every VM there is.
	if empty.Hash != none.Hash || strings.Contains(render(none, opts(t)).Content, "smbios") {
		t.Error("a VM that did not ask has changed")
	}
}

// A guest wants the mounts that hold what it reads from the host, by their
// paths as written and as they are, and looks for them before each start.
func TestMountsFor(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	check := func(name, got string, paths ...string) {
		t.Helper()
		section, _, _ := strings.Cut(got, "[Service]")
		for _, p := range paths {
			wantAll(t, name, section, `WantsMountsFor="`+dir+p+`"`+"\n")
		}
		if n := strings.Count(got, "WantsMountsFor="); n != len(paths) {
			t.Errorf("%s: %d WantsMountsFor= lines, want %d:\n%s", name, n, len(paths), got)
		}
		if want := map[bool]int{true: 1}[len(paths) > 0]; strings.Count(got, "internal mounts-ready --unit spawnah-lab-") != want {
			t.Errorf("%s: want %d mounts-ready:\n%s", name, want, got)
		}
	}
	container := func(ct resource.Container) string {
		ct.Machine, ct.Image, ct.Command = "lab-web", "x", []string{"/bin/x"}
		return render(resource.Resource{Project: "lab", Kind: resource.KindContainer, Name: "web", Container: &ct}, opts(t)).Content
	}
	vm := func(v resource.VM) string {
		v.Machine, v.Image = "lab-db", "x"
		return render(resource.Resource{Project: "lab", Kind: resource.KindVM, Name: "db", VM: &v}, opts(t)).Content
	}
	check("no files", container(resource.Container{}))
	check("container", container(resource.Container{
		Binds:       []string{dir + "/link/site:/srv:ro", dir + "/data:/data"},
		Credentials: map[string]string{"key": dir + "/key.cred"},
	}), "/link/site", "/real/site", "/data", "/key.cred")
	check("vm, no files", vm(resource.VM{}))
	check("vm", vm(resource.VM{
		UKI: dir + "/uki", SecureBootVars: dir + "/vars",
		Files:       map[string]string{"/etc/a": dir + "/a", "/etc/b": dir + "/a"},
		Credentials: map[string]string{"c": dir + "/c"},
		Secrets:     map[string]string{"s": dir + "/s"},
	}), "/uki", "/vars", "/a", "/c", "/s")
	deps, _ := mountsFor(Options{}, "x.service", `/nowhere/a b%"\`, "")
	if want := `WantsMountsFor="/nowhere/a b%%\"\\"` + "\n"; deps != want {
		t.Errorf("got %s, want %s", deps, want)
	}
}

// A unit names what it runs, not the tool that wrote it: no comment above
// it and no tool's name in its description, for whatever lists it.
func TestUnitsCarryNoAttribution(t *testing.T) {
	c, err := config.Parse(spec+"\n[container.ct]\nimage = \"docker.io/library/busybox:1\"\ncommand = [\"/bin/true\"]\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[resource.Kind]bool{}
	for _, r := range resource.FromConfig(c) {
		kinds[r.Kind] = true
		f := render(r, opts(t))
		if strings.HasPrefix(f.Content, "#") {
			t.Errorf("%s starts with a comment:\n%s", r.ID(), f.Content)
		}
		want := "Description=" + map[resource.Kind]string{resource.KindNetwork: "network", resource.KindVM: "vm", resource.KindContainer: "container"}[r.Kind] + " " + r.Project + "/" + r.Name + "\n"
		if !strings.Contains(f.Content, want) {
			t.Errorf("%s: no %q in:\n%s", r.ID(), want, f.Content)
		}
	}
	if len(kinds) != 3 {
		t.Errorf("kinds rendered: %v", kinds)
	}
}

// Variables from files reach nspawn through ct-run, which only a container
// that has them is given: the unit holds their names and paths.
func TestContainerEnvFilesUnit(t *testing.T) {
	parse := func(extra string) File {
		c, err := config.Parse("project = \"lab\"\n[container.db]\nimage = \"x\"\ncommand = [\"/bin/db\"]\n"+extra, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return render(resource.FromConfig(c)[0], opts(t))
	}
	f := parse("env_files = { PW = \"/etc/pw\", KEY = \"/etc/key.cred\" }\nenv = { A = \"1\" }\n")
	wantAll(t, "container", f.Content,
		"\nLoadCredentialEncrypted=KEY:/etc/key.cred\nLoadCredential=PW:/etc/pw\n",
		"\nExecStart=/usr/local/bin/spawnah internal ct-run --env KEY --env PW -- /usr/bin/systemd-nspawn --quiet ",
		" --setenv=A=1 --setenv=KEY --setenv=PW -- /bin/db\n",
		"WantsMountsFor=\"/etc/pw\"\n", "WantsMountsFor=\"/etc/key.cred\"\n",
		`"env_files":{"KEY":"/etc/key.cred","PW":"/etc/pw"}`)
	plain := parse("")
	for _, no := range []string{"ct-run", "env_files", "LoadCredential"} {
		if strings.Contains(plain.Content, no) {
			t.Errorf("a container with no env_files has %q:\n%s", no, plain.Content)
		}
	}
	wantAll(t, "container", plain.Content, "\nExecStart=/usr/bin/systemd-nspawn --quiet ")
}

// A guest's ports are on record in its unit, and are no part of its hash or
// of what it runs: a unit given new ones is the one that would be written.
func TestRespec(t *testing.T) {
	parse := func(ports string) []resource.Resource {
		c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n"+
			"[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.50.0.20\"\n"+ports+
			"[container.dns]\nimage = \"x\"\ncommand = [\"/bin/dns\"]\nnetworks = [\"lan\"]\nip = \"10.50.0.30\"\n"+strings.ReplaceAll(ports, "8443", "9443"), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return resource.FromConfig(c)
	}
	plain, with := parse(""), parse("ports = [\"8443:443\"]\n")
	for i, r := range with {
		if r.Hash != plain[i].Hash || r.DiskHash != plain[i].DiskHash {
			t.Errorf("%s: its ports change its hash", r.ID())
		}
		if r.Kind == resource.KindNetwork {
			continue
		}
		if strings.Contains(plain[i].SpecJSON(), "ports") {
			t.Errorf("%s: ports in the record of a guest with none", r.ID())
		}
		was, want := render(plain[i], opts(t)).Content, render(r, opts(t)).Content
		if was == want || !strings.Contains(want, "443:443\"]") {
			t.Errorf("%s: its ports are not on record", r.ID())
		}
		if got, err := Respec(was, r.SpecJSON()); err != nil || got != want {
			t.Errorf("%s: %v\n%s\nwant:\n%s", r.ID(), err, got, want)
		}
	}
	if _, err := Respec("[Unit]\nSpec={}\n", "{}"); err == nil {
		t.Error("a unit that is not spawnah's is taken")
	}
}

func TestContainerByDHCPUnit(t *testing.T) {
	for _, c := range []struct{ keys, link, resolv string }{
		{"macvlan = \"eno1.20\"\n", "kind=macvlan,parent=eno1.20,mac=MAC,address=dhcp\n", " --bind-ro=/run/systemd/network/spawnah/lab-web/resolv.conf:/etc/resolv.conf "},
		{"ipvlan = \"eno1\"\nnetworks = [\"lan\"]\n", "kind=ipvlan,parent=eno1,address=dhcp\n", " --bind-ro=/run/systemd/network/spawnah/lab-web/resolv.conf:/etc/resolv.conf "},
		// One of its own is left to it.
		{"interface = \"eno2\"\nbinds = [\"/srv/resolv:/etc/resolv.conf:ro\"]\n", "kind=interface,parent=eno2,address=dhcp\n", " --bind-ro=/srv/resolv:/etc/resolv.conf "},
	} {
		cfg, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\nmode = \"isolated\"\n[container.web]\nimage = \"x\"\n"+
			"command = [\"/bin/httpd\"]\naddress = \"dhcp\"\n"+c.keys, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		rs := resource.FromConfig(cfg)
		ct := rs[len(rs)-1]
		got := render(ct, opts(t)).Content
		wantAll(t, c.keys, got, strings.Replace(c.link, "MAC", ct.Container.HostLink.MAC, 1), " --resolv-conf=off", c.resolv, "\nTimeoutStartSec=150\n")
		if n := strings.Count(got, ":/etc/resolv.conf "); n != 1 {
			t.Errorf("%s%d files for its resolv.conf:\n%s", c.keys, n, got)
		}
	}
}
