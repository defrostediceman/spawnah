// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// load is a spec as cmdExport reads it, in a directory whose other files are
// not there.
func load(t *testing.T, spec string) (*config.Config, map[string][]config.Note) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spawnah.toml")
	if err := os.WriteFile(path, []byte("project = \"lab\"\n"+spec), 0o600); err != nil {
		t.Fatal(err)
	}
	c, notes, err := config.LoadPortable(path, "")
	if err != nil {
		t.Fatal(err)
	}
	return c, notes
}

func render(t *testing.T, spec string, names ...string) (map[string]string, []string) {
	t.Helper()
	c, notes := load(t, spec)
	files, warnings, err := Render(resource.FromConfig(c), func(r resource.Resource) bool {
		if len(names) == 0 {
			return true
		}
		for _, n := range names {
			if r.Name == n {
				return true
			}
		}
		return false
	}, Options{Arch: "amd64", Notes: notes})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		if _, ok := out[f.Path]; ok {
			t.Errorf("%s twice", f.Path)
		}
		out[f.Path] = f.Content
		if f.Link != "" {
			out[f.Path] = "-> " + f.Link
		}
	}
	return out, warnings
}

func bridge(name string) string { return resource.BridgeName("lab", name) }

func netFile(name, ext string) string { return NetworkDir + "/10-" + bridge(name) + ext }

func check(t *testing.T, what, got string, want, not []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s has no %q:\n%s", what, w, got)
		}
	}
	for _, n := range not {
		if strings.Contains(got, n) {
			t.Errorf("%s has %q:\n%s", what, n, got)
		}
	}
}

func warned(t *testing.T, warnings []string, want ...string) {
	t.Helper()
	for _, w := range want {
		found := false
		for _, got := range warnings {
			found = found || strings.HasPrefix(got, w)
		}
		if !found {
			t.Errorf("no warning %q in %q", w, warnings)
		}
	}
}

func TestNetworks(t *testing.T) {
	for _, tc := range []struct {
		name, spec string
		want, not  []string
		warn       []string
	}{
		{
			name: "nat",
			spec: `[network.lan]
subnet = "10.50.0.0/24"
[vm.web]
image = "quay.io/fedora/fedora-bootc:45"
networks = ["lan"]
ip = "10.50.0.11"
mac = "52:54:00:00:00:11"
`,
			want: []string{"[Match]\nName=" + bridge("lan") + "\n", "Address=10.50.0.1/24\n", "ConfigureWithoutCarrier=yes\n",
				"DHCPServer=yes\n", "IPMasquerade=ipv4\n", "EmitRouter=yes\nEmitDNS=yes\n",
				"DefaultLeaseTimeSec=600\nMaxLeaseTimeSec=600\n",
				"[DHCPServerStaticLease]\nMACAddress=52:54:00:00:00:11\nAddress=10.50.0.11\n"},
			not:  []string{"IPv4Forwarding"},
			warn: []string{"network.lan: mode: guests are not held", "network.lan: mode: new connections", "network.lan: ip: networkd gives a reserved address"},
		},
		{
			name: "routed",
			spec: "[network.lan]\nsubnet = \"10.50.0.0/24\"\nmode = \"routed\"\n",
			want: []string{"IPv4Forwarding=yes\n", "EmitRouter=yes\n"},
			not:  []string{"IPMasquerade", "StaticLease", "LeaseTimeSec"},
		},
		{
			name: "isolated",
			spec: "[network.lan]\nsubnet = \"10.50.0.0/24\"\nmode = \"isolated\"\n",
			want: []string{"DHCPServer=yes\n", "IPv4Forwarding=no\n", "EmitRouter=no\nEmitDNS=no\n"},
			not:  []string{"IPMasquerade"},
			warn: []string{"network.lan: mode: guests can still reach the host"},
		},
		{
			name: "no default route",
			spec: "[network.lan]\nsubnet = \"10.50.0.0/24\"\ndefault_route = false\n",
			want: []string{"IPMasquerade=ipv4\n", "EmitRouter=no\nEmitDNS=no\n"},
		},
		{
			name: "switch",
			spec: "[network.lan]\nmode = \"switch\"\n",
			want: []string{"ConfigureWithoutCarrier=yes\n"},
			not:  []string{"Address=", "DHCPServer", "IPMasquerade"},
		},
		{
			name: "isolate guests",
			spec: "[network.lan]\nsubnet = \"10.50.0.0/24\"\nisolate_guests = true\n",
			want: []string{"IPMasquerade=ipv4\n"},
			warn: []string{"network.lan: isolate_guests: "},
		},
		{
			name: "block",
			spec: "[network.lan]\nsubnet = \"10.50.0.0/24\"\nblock = [\"private\", \"host\"]\n",
			want: []string{"IPMasquerade=ipv4\n"},
			warn: []string{"network.lan: block: not held: networkd has no firewall. Drop new connections from " + bridge("lan") + " to host, private "},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, warnings := render(t, tc.spec)
			if got := files[netFile("lan", ".netdev")]; !strings.Contains(got, "[NetDev]\nName="+bridge("lan")+"\nKind=bridge\n") {
				t.Errorf("netdev:\n%s", got)
			}
			check(t, "network", files[netFile("lan", ".network")], tc.want, tc.not)
			warned(t, warnings, tc.warn...)
		})
	}
}

func TestVM(t *testing.T) {
	files, warnings := render(t, `
[network.lan]
subnet = "10.50.0.0/24"
isolate_guests = true

[network.back]
subnet = "10.60.0.0/24"

[vm.db]
image = "quay.io/fedora/fedora-bootc:45"

[vm.web]
image = "quay.io/fedora/fedora-bootc:45"
memory = "2G"
cpus = 2
networks = ["lan", "back"]
mac = "52:54:00:00:00:11"
ip = "10.50.0.11"
tpm = true
data = "10G"
ephemeral = true
max_uptime = "1h"
healthy_status = "ok"
depends_on = ["db"]
display = "vnc"
inject = { hostname = "web", root_ssh_keys = ["ssh-ed25519 AAAA one", "ssh-ed25519 AAAA two"], credential_commands = { token = ["/usr/bin/true"] } }
`, "web")
	svc := files[UnitDir+"/vmspawn-lab-web.service"]
	check(t, "unit", svc, []string{
		"ExecStart=/usr/bin/systemd-vmspawn --machine=lab-web --image=/var/lib/vmspawn/lab-web/disk.raw --cpus=2 --ram=2147483648 --console=headless --keep-unit --ephemeral",
		"--bind-volume=fs:spawnah-lab-web::read-only=no,create=open",
		"--tpm=yes --tpm-state=/var/lib/vmspawn/lab-web/tpm",
		"--set-credential=system.hostname:web",
		`"--set-credential=ssh.authorized_keys.root:ssh-ed25519 AAAA one\\nssh-ed25519 AAAA two\\n"`,
		"ifname=vt-lab-web,", "mac=52:54:00:00:00:11,addr=0xc.0", "-vnc unix:/run/vmspawn-lab-web/vnc", "-device pvpanic\"\n",
		"RuntimeDirectory=vmspawn-lab-web\n",
		"Restart=always\nRuntimeMaxSec=3600\n",
		"\nAfter=vmspawn-lab-db.service\n",
		"Wants=systemd-networkd.service\n", unit.NoIOUring + "TemporaryFileSystem=/var/tmp:mode=0700\n",
		"Requires=prepare-vmspawn-lab-web.service\nAfter=prepare-vmspawn-lab-web.service\n",
		"Requires=prepare-data-lab-web.service\nAfter=prepare-data-lab-web.service\n",
		"WantsMountsFor=/var/lib/vmspawn/lab-web\nWantsMountsFor=/var/lib/storage/spawnah-lab-web.volume\n",
		"[Install]\nWantedBy=multi-user.target\n",
	}, []string{"RequiresMountsFor", "network-online", "Wants=vmspawn-lab-db"})
	check(t, "first card", files[NetworkDir+"/10-vt-lab-web.network"],
		[]string{"Name=vt-lab-web\nKind=tun\n", "Bridge=" + bridge("lan") + "\n", "[Bridge]\nIsolated=yes\n"}, nil)
	tap := resource.ExtraTap("lab", "web", "network back")
	check(t, "second card", files[NetworkDir+"/10-"+tap+".network"],
		[]string{"Bridge=" + bridge("back") + "\n"}, []string{"Isolated"})
	if got := files[UnitDir+"/multi-user.target.wants/vmspawn-lab-web.service"]; got != "-> "+UnitDir+"/vmspawn-lab-web.service" {
		t.Errorf("the link: %q", got)
	}
	check(t, "preset", files[PresetDir+"/50-vmspawn-lab-web.preset"], []string{"\nenable vmspawn-lab-web.service\n"}, nil)
	// The networks it is on, and not the VM it depends on.
	for _, want := range []string{netFile("lan", ".netdev"), netFile("back", ".network")} {
		if _, ok := files[want]; !ok {
			t.Errorf("no %s", want)
		}
	}
	if _, ok := files[UnitDir+"/vmspawn-lab-db.service"]; ok {
		t.Error("exported a VM that was not named")
	}
	warned(t, warnings, "vm.web: inject.credential_commands: ", "vm.web: ephemeral: ", "vm.web: healthy_status: ")
}

// Nothing rebuilds an exported VM's disk, which is said to one who asked for it.
func TestVMUpgrade(t *testing.T) {
	for upgrade, want := range map[string]int{"": 0, `upgrade = "guest"`: 0, `upgrade = "rebuild"`: 1} {
		_, warnings := render(t, "\n[vm.web]\nimage = \"quay.io/fedora/fedora-bootc:45\"\n"+upgrade+"\n")
		if n := strings.Count(fmt.Sprint(warnings), "upgrade: a moved image does not rebuild the disk"); n != want {
			t.Errorf("%q: %q", upgrade, warnings)
		}
	}
}

func TestVMOther(t *testing.T) {
	files, warnings := render(t, `
[vm.web]
image = "quay.io/fedora/fedora-bootc:45"
bridge = "br0"
autostart = false
restart = "never"
secure_boot = true
log_console = true
inject = { console_autologin = true, reboot_on_panic = true, credentials = { a = "/etc/lab/a", b = "/etc/lab/b.cred" }, files = { "/etc/motd" = "/etc/motd" } }
`)
	svc := files[UnitDir+"/vmspawn-lab-web.service"]
	check(t, "unit", svc, []string{
		"--console=read-only", "--secure-boot=yes --firmware-features=enrolled-keys",
		`"--set-credential=sysctl.extra:kernel.panic = 10\\n"`, "$${TERM}",
		"LoadCredentialEncrypted=b:/etc/lab/b.cred\n", "--load-credential=a:/etc/lab/a --load-credential=b:%d/b",
		"Restart=no\nRestartSec=5\n", "LogRateLimitIntervalSec=0\n",
	}, []string{"[Install]", "network-online"})
	for path := range files {
		if strings.Contains(path, ".wants/") || strings.Contains(path, "preset") {
			t.Errorf("%s, with autostart off", path)
		}
	}
	check(t, "card", files[NetworkDir+"/10-vt-lab-web.network"], []string{"Bridge=br0\n"}, nil)
	warned(t, warnings, "vm.web: bridge: ", "vm.web: inject.files: ", "vm.web: files: the host must have /etc/lab/a and /etc/lab/b.cred",
		"vm.web: host: its address on bridge br0 is ")
	for _, w := range warnings {
		if strings.Contains(w, "ephemeral") {
			t.Errorf("unexpected warning %q", w)
		}
	}
}

func TestContainer(t *testing.T) {
	files, warnings := render(t, `
[network.lan]
subnet = "10.50.0.0/24"
isolate_guests = true

[network.back]
subnet = "10.60.0.0/24"

[vm.db]
image = "quay.io/fedora/fedora-bootc:45"

[container.web]
image = "docker.io/library/caddy:2"
entrypoint = ["/usr/bin/caddy"]
command = ["run", "--config", "/etc/caddy/Caddy file"]
env = { B = "two words", A = "1" }
workdir = "/srv"
user = "1000"
binds = ["/srv/site:/srv:ro", "/var/lib/caddy:/data"]
capabilities = ["CAP_NET_RAW"]
credentials = { key = "/etc/lab/key.cred" }
memory = "256M"
cpus = 1.5
restart = "on-failure"
depends_on = ["db"]
networks = ["lan", "back"]
mac = "52:54:00:00:00:30"
ip = "10.50.0.30"
`, "web")
	ns := files[NspawnDir+"/lab-web.nspawn.in"]
	check(t, ".nspawn", ns, []string{
		"[Exec]\nBoot=no\n", "ProcessTwo=yes\n", "PrivateUsers=pick\n", "ResolvConf=copy-uplink\n",
		"Capability=CAP_NET_RAW\n",
		"Volatile=overlay\n", "PrivateUsersOwnership=map\n", "BindReadOnly=/srv/site:/srv\n", "Bind=/var/lib/caddy:/data:idmap\n",
		"[Network]\nBridge=" + bridge("lan") + "\n",
	}, []string{"Private=no", "VirtualEthernet=no", "User=", "WorkingDirectory=", "Environment=", "Parameters="})
	dropIn := files[UnitDir+"/systemd-nspawn@lab-web.service.d/spawnah.conf"]
	dev := `sys-subsystem-net-devices-sp\x2d` + strings.TrimPrefix(bridge("lan"), "sp-") + ".device"
	check(t, "drop-in", dropIn, []string{
		"Requires=" + dev + "\nAfter=" + dev + "\n",
		"Wants=systemd-networkd.service\nAfter=systemd-networkd.service\n",
		"\nAfter=vmspawn-lab-db.service\n",
		"Requires=prepare-nspawn-lab-web.service\nAfter=prepare-nspawn-lab-web.service\n",
		"WantsMountsFor=/var/lib/machines/lab-web\nWantsMountsFor=/srv/site\nWantsMountsFor=/var/srv/site\nWantsMountsFor=/var/lib/caddy\nWantsMountsFor=/etc/lab/key.cred\n",
		"MemoryMax=268435456\n", "CPUQuota=150%\n", "Restart=on-failure\n",
		"LoadCredentialEncrypted=key:/etc/lab/key.cred\n",
		"ExecStartPre=/bin/bash -ec ", " bash /etc/systemd/nspawn/lab-web.nspawn.in /var/lib/machines/.lab-web.image-config /var/lib/machines/lab-web /run/systemd/nspawn/lab-web.nspawn /etc/systemd/nspawn/lab-web.nspawn " +
			"\"\timage-env\" --setenv=A=1 \"--setenv=B=two words\" --chdir=/srv --user=1000 -- /usr/bin/caddy run --config \"/etc/caddy/Caddy file\"\n",
		"ExecStart=\nExecStart=/usr/bin/systemd-nspawn --quiet --keep-unit --boot --link-journal=try-guest --network-veth -U --settings=override --machine=%i --load-credential=key:%d/key\n",
		"machinectl show --property=Leader --value lab-web", " sh lab-web ${MAINPID}\n",
		"ip link set dev host0 address 52:54:00:00:00:30", "ip address add 10.50.0.30/24 dev host0",
		"ip route add default via 10.50.0.1 dev host0", "$$pid",
	}, []string{"Wants=vmspawn-lab-db"})
	if got := files[UnitDir+"/multi-user.target.wants/systemd-nspawn@lab-web.service"]; got != "-> "+nspawnTemplate {
		t.Errorf("the link: %q", got)
	}
	check(t, "preset", files[PresetDir+"/50-nspawn-lab-web.preset"], []string{"\nignore systemd-nspawn@.service\n"}, nil)
	check(t, "port", files[NetworkDir+"/10-vb-lab-web.network"],
		[]string{"Name=vb-lab-web\nKind=veth\n", "KeepMaster=yes\n", "[Bridge]\nIsolated=yes\n"}, []string{"Bridge=sp-"})
	if set, all := strings.Count(dropIn, "setpriv --no-new-privs nsenter "), strings.Count(dropIn, "nsenter "); all < 4 || set != all {
		t.Errorf("%d of %d nsenter commands are under setpriv:\n%s", set, all, dropIn)
	}
	check(t, "lease", files[netFile("lan", ".network")],
		[]string{"MACAddress=52:54:00:00:00:30\nAddress=10.50.0.30\n"}, nil)
	warned(t, warnings, "container.web: networks: only its first network, lan,",
		"container.web: networks: its program may start before",
		"container.web: files: the host must have /srv/site, /var/lib/caddy and /etc/lab/key.cred")
}

func TestContainerHostNetworks(t *testing.T) {
	for _, tc := range []struct {
		name, spec string
		want, not  []string
		warn       []string
	}{
		{
			name: "the host's",
			spec: "",
			want: []string{"ResolvConf=copy-host\n", "[Network]\nPrivate=no\nVirtualEthernet=no\n"},
			not:  []string{"nsenter", "Requires=sys", "systemd-networkd", "ExecStart="},
		},
		{
			name: "macvlan",
			spec: "macvlan = \"eth1\"\naddress = \"192.168.1.50/24\"\ngateway = \"192.168.1.1\"\n",
			want: []string{"MACVLAN=eth1\n", "VirtualEthernet=no\n", "ResolvConf=copy-uplink\n",
				"ip address add 192.168.1.50/24 dev mv-eth1", "ip route add default via 192.168.1.1 dev mv-eth1",
				`Requires=sys-subsystem-net-devices-eth1.device`},
		},
		{
			name: "ipvlan, no way out",
			spec: "ipvlan = \"eth1\"\naddress = \"192.168.1.50/24\"\n",
			want: []string{"IPVLAN=eth1\n", "ResolvConf=off\n", "ip address add 192.168.1.50/24 dev iv-eth1"},
			not:  []string{"route add", "link set dev iv-eth1 address"},
		},
		{
			name: "bridge",
			spec: "bridge = \"br0\"\naddress = \"192.168.1.50/24\"\n",
			want: []string{"[Network]\nBridge=br0\n", "dev host0"},
			not:  []string{"VirtualEthernet=no"},
		},
		{
			name: "interface",
			spec: "interface = \"eth5\"\naddress = \"192.168.1.50/24\"\n",
			want: []string{"Interface=eth5\n", "VirtualEthernet=no\n", "ip address add 192.168.1.50/24 dev eth5"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, warnings := render(t, "[container.web]\nimage = \"docker.io/library/caddy:2\"\n"+tc.spec)
			all := files[NspawnDir+"/lab-web.nspawn.in"] + files[UnitDir+"/systemd-nspawn@lab-web.service.d/spawnah.conf"]
			check(t, "files", all, tc.want, tc.not)
			warned(t, warnings, tc.warn...)
		})
	}
}

func TestContainerNoIP(t *testing.T) {
	_, warnings := render(t, `
[network.lan]
subnet = "10.50.0.0/24"

[container.web]
image = "docker.io/library/caddy:2"
networks = ["lan"]
`)
	warned(t, warnings, "container.web: ip: ")
}

func TestDeviceUnit(t *testing.T) {
	for in, want := range map[string]string{
		"sp-0123456789": `sys-subsystem-net-devices-sp\x2d0123456789.device`,
		"eth0.22":       "sys-subsystem-net-devices-eth0.22.device",
	} {
		if got := deviceUnit(in); got != want {
			t.Errorf("deviceUnit(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQuote(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"plain", "plain"},
		{"two words", `"two words"`},
		{"tab\there", "\"tab\there\""},
		{`say "hi"`, `'say "hi"'`},
		{`a"b`, `'a"b'`},
		{"it's", `"it's"`},
		{`back\slash`, `back\slash`},
		{`a \ b`, `"a \ b"`},
		{`end\`, `"end\"`},
		{`a b\`, `"a b\"`},
		{"$HOME", "$HOME"},
		{"100%", "100%"},
		{"", `""`},
	} {
		var x exporter
		if got := x.quote(resource.Resource{}, "command", tc.in); got != tc.want || x.err != nil {
			t.Errorf("quote(%q) = %q, %v; want %q", tc.in, got, x.err, tc.want)
		}
	}
	for _, in := range []string{`it's "quoted"`, "two\nlines"} {
		var x exporter
		if x.quote(resource.Resource{Kind: resource.KindContainer, Name: "web"}, "command", in); x.err == nil {
			t.Errorf("quote(%q) took it", in)
		}
	}
}

func TestUnquotable(t *testing.T) {
	c, err := config.Parse(`project = "lab"
[container.web]
image = "docker.io/library/caddy:2"
command = ["sh", "-c", "echo \"it's\""]
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := Render(resource.FromConfig(c), func(resource.Resource) bool { return true }, Options{})
	if err == nil || files != nil || !strings.Contains(err.Error(), "container.web: program: ") {
		t.Errorf("files %v, err %v", files, err)
	}
}

// A .nspawn file could hold only the values of a container's env_files, so
// such a container is refused, and the others are exported without it.
func TestEnvFilesRefused(t *testing.T) {
	spec := "[container.db]\nimage = \"x\"\nenv_files = { PW = \"/etc/pw\" }\n[container.web]\nimage = \"x\"\n"
	c, _ := load(t, spec)
	files, _, err := Render(resource.FromConfig(c), func(resource.Resource) bool { return true }, Options{})
	if err == nil || files != nil || !strings.HasPrefix(err.Error(), "container.db: env_files: ") {
		t.Errorf("files %v, err %v", files, err)
	}
	if files, _ := render(t, spec, "web"); len(files) == 0 {
		t.Error("the other container is not exported by itself")
	}
}

func TestPortsWarned(t *testing.T) {
	_, warnings := render(t, "[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.50.0.20\"\nports = [\"8443:443\"]\n"+
		"[container.dns]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.50.0.30\"\nports = [\"53:53/udp\"]\n")
	for _, want := range []string{"publish 8443:443 with DNAT rules of your own, to 10.50.0.20", "publish 53:53/udp with DNAT rules of your own, to 10.50.0.30"} {
		if !strings.Contains(strings.Join(warnings, "\n"), want) {
			t.Errorf("no %q in %v", want, warnings)
		}
	}
}

// Nothing on a host without spawnah would ask for the address, so such a
// container is refused, and the others are exported without it.
func TestContainerByDHCPRefused(t *testing.T) {
	spec := "[container.cam]\nimage = \"x\"\nmacvlan = \"eno1\"\naddress = \"dhcp\"\n[container.web]\nimage = \"x\"\n"
	c, _ := load(t, spec)
	files, _, err := Render(resource.FromConfig(c), func(resource.Resource) bool { return true }, Options{})
	if err == nil || files != nil || !strings.HasPrefix(err.Error(), "container.cam: address: ") {
		t.Errorf("files %v, err %v", files, err)
	}
	if files, _ := render(t, spec, "web"); len(files) == 0 {
		t.Error("the other container is not exported by itself")
	}
}
