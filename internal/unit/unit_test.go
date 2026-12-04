package unit

import (
	"path/filepath"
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
	dir := t.TempDir()
	return Options{Bin: "/usr/local/bin/spawnah", UnitDir: filepath.Join(dir, "system"), NetworkdDir: filepath.Join(dir, "network")}
}

func byExt(files []File) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		out[filepath.Ext(f.Path)] = f.Content
	}
	return out
}

func wantAll(t *testing.T, name, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s: missing %q in:\n%s", name, w, got)
		}
	}
}

func TestNetworkFiles(t *testing.T) {
	rs, o := resources(t), opts(t)
	lan := rs["network.lan"]
	files := Files(lan, o)
	if len(files) != 3 || filepath.Base(files[0].Path) != "spawnah-lab-net-lan.service" {
		t.Fatalf("files = %v", files)
	}
	f := byExt(files)
	br := lan.Network.Bridge

	wantAll(t, "service", f[".service"],
		"ExecStart=/usr/local/bin/spawnah internal net-up --bridge "+br+" --subnet 10.50.0.0/24 --mode nat",
		"ExecStop=/usr/local/bin/spawnah internal net-down --bridge "+br,
		"[X-Spawnah]\nProject=lab\nKind=net\nName=lan\nHash="+lan.Hash+"\n")
	wantAll(t, "netdev", f[".netdev"], "Name="+br+"\nKind=bridge")
	wantAll(t, "network", f[".network"], "[Match]\nName="+br, "Address=10.50.0.1/24", "DHCPServer=yes", "IPMasquerade=ipv4")

	iso := byExt(Files(rs["network.dmz"], o))[".network"]
	if strings.Contains(iso, "IPMasquerade") {
		t.Errorf("isolated network masquerades:\n%s", iso)
	}
	wantAll(t, "isolated", iso, "EmitRouter=no")
}

func TestVMFiles(t *testing.T) {
	rs, o := resources(t), opts(t)
	web := rs["vm.web"]
	f := byExt(Files(web, o))
	dir := "/var/lib/spawnah/lab/vms/web"

	wantAll(t, "service", f[".service"],
		"Requires=spawnah-lab-net-lan.service\nAfter=spawnah-lab-net-lan.service",
		"ExecStart=/usr/bin/systemd-vmspawn --machine=lab-web --image="+dir+"/disk.raw --cpus=2 --ram=4294967296 --console=headless --keep-unit --network-tap --tpm=yes --tpm-state="+dir+"/tpm --secure-boot=no",
		"--load-credential=ssh.authorized_keys.root:"+dir+"/creds/ssh.authorized_keys.root",
		"--load-credential=system.hostname:"+dir+"/creds/system.hostname",
		"ExecStop=/usr/local/bin/spawnah internal vm-poweroff --machine lab-web --timeout 90s",
		"KillMode=mixed",
		"DiskHash="+web.DiskHash+"\n")
	wantAll(t, "tap", f[".network"], "[Match]\nKind=tun\nName=vt-lab-web", "Bridge="+web.VM.Bridge)

	solo := Files(rs["vm.solo"], o)
	if len(solo) != 1 {
		t.Fatalf("vm without a network: files = %v", solo)
	}
	if s := solo[0].Content; strings.Contains(s, "--network-tap") || strings.Contains(s, "Requires=") || strings.Contains(s, "--load-credential") {
		t.Errorf("vm without a network or inject:\n%s", s)
	}
	wantAll(t, "solo", solo[0].Content, "--tpm=no")
}

// Paths must cover every file Files can produce, or delete would leave some behind.
func TestPathsCoverFiles(t *testing.T) {
	rs, o := resources(t), opts(t)
	for id, r := range rs {
		have := map[string]bool{}
		for _, p := range Paths(r.Project, r.Kind, r.Name, o) {
			have[p] = true
		}
		for _, f := range Files(r, o) {
			if !have[f.Path] {
				t.Errorf("%s: Paths lacks %s", id, f.Path)
			}
		}
	}
}

// Networkd files must sort ahead of systemd's own 80-vm-vt.network.
func TestNetworkdFilesSortFirst(t *testing.T) {
	rs, o := resources(t), opts(t)
	for _, f := range Files(rs["vm.web"], o)[1:] {
		if base := filepath.Base(f.Path); base >= "80-vm-vt.network" {
			t.Errorf("%s does not sort before 80-vm-vt.network", base)
		}
	}
}

func TestMetadataRoundTrip(t *testing.T) {
	rs, o := resources(t), opts(t)
	for id, r := range rs {
		if !strings.Contains(Files(r, o)[0].Content, "["+host.Section+"]") {
			t.Errorf("%s: unit has no %s section", id, host.Section)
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
	}
	for in, want := range cases {
		if got := quoteArgs(in); got != want {
			t.Errorf("quoteArgs(%q) = %s; want %s", in, got, want)
		}
	}
}
