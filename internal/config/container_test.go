// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContainers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := `project = "lab"
[vm.web]
image = "x"
depends_on = ["mqtt"]
[container.mqtt]
image = "docker.io/library/eclipse-mosquitto:2"
entrypoint = ["mosquitto"]
command = ["-c", "/etc/m.conf"]
binds = ["conf/m.conf:/etc/m.conf:ro", "/var/lib/mqtt:/data"]
env = { LANG = "C.UTF-8" }
capabilities = ["CAP_NET_RAW"]
memory = "256M"
cpus = 0.5
restart = "always"
env_files = { DB_PASSWORD = "token", API_KEY = "/etc/key.cred" }
[container.mqtt.credentials]
token = "token"
`
	c, err := Parse(spec, dir)
	if err != nil {
		t.Fatal(err)
	}
	ct := c.Containers["mqtt"]
	if ct.MAC != "" || len(ct.ExtraMACs) != 0 {
		t.Errorf("a container on the host's network has addresses: %+v", ct)
	}
	if ct.Image != "docker.io/library/eclipse-mosquitto:2" || ct.Entrypoint[0] != "mosquitto" || ct.Restart != "" || !ct.Starts() ||
		ct.Binds[0] != filepath.Join(dir, "conf/m.conf")+":/etc/m.conf:ro" || ct.Binds[1] != "/var/lib/mqtt:/data" ||
		ct.EnvFiles["DB_PASSWORD"] != filepath.Join(dir, "token") || ct.EnvFiles["API_KEY"] != "/etc/key.cred" ||
		ct.Credentials["token"] != filepath.Join(dir, "token") {
		t.Errorf("container = %+v", ct)
	}
	base := "project = \"lab\"\n[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\n"
	for in, want := range map[string]string{
		"project = \"lab\"\n[container.a]\ncommand = [\"/bin/x\"]\n":        "image is required",
		strings.Replace(base, `"x"`, `"my image"`, 1):                       "contains whitespace",
		strings.Replace(base, `"x"`, `"--root=/"`, 1):                       "not an image reference",
		base + "entrypoint = []\n":                                          "leave it out for the image's",
		base + "entrypoint = [\"\"]\n":                                      "an empty program",
		strings.Replace(base, "/bin/x", "a\\nb", 1):                         "control character",
		base + "binds = [\"/a\"]\n":                                         `want "HOST:CONTAINER"`,
		base + "binds = [\"/a:b\"]\n":                                       "the second a full path",
		base + "binds = [\"/a:/b:rw\"]\n":                                   `want "HOST:CONTAINER"`,
		base + "binds = [\"/a:/b\", \"/c:/b\"]\n":                           "/b is mounted on twice",
		base + "binds = [\"/a:/\"]\n":                                       "not onto /, /proc",
		base + "binds = [\"/a:/proc/x\"]\n":                                 "not onto /, /proc",
		base + "user = \"Bad User\"\n":                                      "a user name or number",
		base + "capabilities = [\"NET_RAW\"]\n":                             "not a capability's name, such as CAP_NET_RAW",
		base + "capabilities = [\"CAP_NET_ADMN\"]\n":                        "not a capability's name",
		base + "capabilities = [\"CAP_ALL\"]\n":                             "not a capability's name",
		base + "memory = \"1M\"\n":                                          "at least 16M",
		base + "cpus = -1.0\n":                                              "from 0.01 up",
		base + "restart = \"sometimes\"\n":                                  "want always, on-failure or never",
		base + "depends_on = [\"a\"]\n":                                     "container.a: depends_on names itself",
		base + "env = { \"A-B\" = \"x\" }\n":                                "env.A-B",
		base + "[vm.a]\nimage = \"x\"\n":                                    "vm.a has the name",
		base + "env_files = { \"A-B\" = \"/x\" }\n":                         "env_files.A-B: a name of letters",
		base + "env_files = { A = \"\" }\n":                                 `env_files: "A": needs the path of a file`,
		base + "env_files = { A = \"/a b\" }\n":                             `env_files.A: "/a b": the path must not contain a space`,
		base + "env_files = { A = \"/a\\\\\" }\n":                           "the path must not contain a space, a backslash",
		base + "env = { A = \"x\" }\nenv_files = { A = \"/a\" }\n":          "env_files.A: is in env too",
		base + "credentials = { A = \"/x\" }\nenv_files = { A = \"/a\" }\n": "env_files.A: is the name of one of its credentials too",
		base + "env_files = { PATH = \"/a\" }\n":                            "env_files.PATH: systemd-nspawn",
		base + "env_files = { LD_PRELOAD = \"/a\" }\n":                      "env_files.LD_PRELOAD: systemd-nspawn",
		base + "env_files = { SYSTEMD_LOG_LEVEL = \"/a\" }\n":               "env_files.SYSTEMD_LOG_LEVEL: systemd-nspawn",
		base + "networks = [\"nope\"]\n":                                    `"nope" is not a defined network`,
		base + "ip = \"10.0.0.9\"\n":                                        "on none of the spec's networks",
		base + "mac = \"02:00:00:00:00:01\"\n":                              "on none of the spec's networks",
	} {
		if _, err := Parse(in, dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

func TestContainerNetworks(t *testing.T) {
	nets := "project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\n[network.san]\nsubnet = \"10.8.0.0/24\"\n"
	c, err := Parse(nets+"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nnetworks = [\"lan\", \"san\"]\nip = \"10.9.0.7\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ct := c.Containers["a"]
	if ct.MAC == "" || len(ct.ExtraMACs) != 1 || ct.ExtraMACs[0] == ct.MAC || ct.IP != "10.9.0.7" {
		t.Errorf("container = %+v", ct)
	}
	for in, want := range map[string]string{
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nnetworks = [\"lan\"]\nip = \"10.8.0.7\"\n": "outside network lan",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nnetworks = [\"lan\"]\nip = \"10.9.0.7\"\n" +
			"[vm.b]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.9.0.7\"\n": "ip 10.9.0.7 is also",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nnetworks = [\"lan\", \"lan\"]\n":                                           `"lan" listed twice`,
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nbridge = \"br0\"\n":                                                        "address is required",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\naddress = \"10.1.0.2/24\"\n":                                               "is for the interface that",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nbridge = \"br0\"\nmacvlan = \"eno1\"\naddress = \"10.1.0.2/24\"\n":         "at most one of them",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nipvlan = \"eno1\"\naddress = \"10.1.0.2\"\n":                               "and its prefix length",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nipvlan = \"eno1\"\naddress = \"10.1.0.0/24\"\n":                            "and its prefix length",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\ninterface = \"eno1\"\naddress = \"10.1.0.2/24\"\ngateway = \"10.2.0.1\"\n": "not another address on 10.1.0.0/24",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nbridge = \"sp-0123456789\"\naddress = \"10.1.0.2/24\"\n":                   "spawnah's own",
		"[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nmacvlan = \"lo\"\naddress = \"10.1.0.2/24\"\n":                             "not an interface name",
	} {
		if _, err := Parse(nets+in, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

func TestContainerHostLink(t *testing.T) {
	_, err := Parse("project = \"lab\"\n[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nbridge = \"br0\"\n"+
		"address = \"192.168.1.050/24\"\ngateway = \"192.168.1.1\"\n", t.TempDir())
	if err == nil {
		t.Fatal("a leading zero is read as an address")
	}
	c, err := Parse("project = \"lab\"\n[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nbridge = \"br0\"\n"+
		"address = \"192.168.1.50/24\"\ngateway = \"192.168.1.1\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ct := c.Containers["a"]
	if kind, parent := ct.HostLink(); kind != "bridge" || parent != "br0" || ct.HostMAC == "" || ct.MAC != "" {
		t.Errorf("container = %+v", ct)
	}
	c, err = Parse("project = \"lab\"\n[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nipvlan = \"eno1\"\naddress = \"10.1.0.2/24\"\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if ct := c.Containers["a"]; ct.HostMAC != "" {
		t.Errorf("an ipvlan has a MAC of its own: %+v", ct)
	}
}

func TestContainerHostLinkErrors(t *testing.T) {
	nets := "project = \"lab\"\n[network.lan]\nsubnet = \"10.9.0.0/24\"\n"
	a := "[container.a]\nimage = \"x\"\ncommand = [\"/bin/x\"]\n"
	b := "[container.b]\nimage = \"x\"\ncommand = [\"/bin/x\"]\n"
	for in, want := range map[string]string{
		a + "networks = [\"lan\"]\ninterface = \"eth0\"\naddress = \"192.168.1.5/24\"\n":                                      "is the name of the container's interface on network lan",
		a + "macvlan = \"eno1\"\naddress = \"10.9.0.5/24\"\n":                                                                 "overlaps network lan",
		a + "macvlan = \"eno1\"\naddress = \"192.168.1.255/24\"\n":                                                            "an IPv4 address of a host",
		a + "macvlan = \"eno1\"\naddress = \"192.168.1.5/24\"\ngateway = \"192.168.1.255\"\n":                                 "not another address on",
		a + "macvlan = \"eno1\"\naddress = \"192.168.1.5/24\"\n" + b + "macvlan = \"eno1\"\naddress = \"192.168.1.5/24\"\n":   "address 192.168.1.5 is also container.a's",
		a + "interface = \"eno1\"\naddress = \"192.168.1.5/24\"\n" + b + "macvlan = \"eno1\"\naddress = \"192.168.1.6/24\"\n": "interface takes it from everything else",
		a + "ipvlan = \"eno1\"\naddress = \"192.168.1.5/24\"\n" + b + "macvlan = \"eno1\"\naddress = \"192.168.1.6/24\"\n":    "not both",
		a + "macvlan = \"eno1\"\n":                                                "or \"dhcp\"",
		a + "macvlan = \"eno1\"\naddress = \"DHCP\"\n":                            "or \"dhcp\"",
		a + "address = \"dhcp\"\n":                                                "address: is for the interface that",
		a + "macvlan = \"eno1\"\naddress = \"dhcp\"\ngateway = \"192.168.1.1\"\n": "gateway: address \"dhcp\" brings its own",
		a + "networks = [\"lan\"]\nip = \"10.9.0.5\"\nports = [\"80:80\"]\nmacvlan = \"eno1\"\naddress = \"dhcp\"\n": "its answers leave by the host's network",
		a + "interface = \"br0\"\naddress = \"192.168.1.5/24\"\n[vm.v]\nimage = \"x\"\nbridge = \"br0\"\n":           "interface takes it from everything else",
	} {
		if _, err := Parse(nets+in, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
	// So are two that ask DHCP, whose addresses nobody knows yet.
	for _, kind := range []string{"macvlan = \"eno1.20\"", "ipvlan = \"eno1\"", "bridge = \"br0\""} {
		dhcp := kind + "\naddress = \"dhcp\"\n"
		c, err := Parse(nets+a+"networks = [\"lan\"]\n"+dhcp+b+dhcp, t.TempDir())
		if err != nil {
			t.Errorf("%s: %v", kind, err)
		} else if ct := c.Containers["a"]; ct.Address != AddressDHCP || (ct.HostMAC == "") != (ct.Ipvlan != "") {
			t.Errorf("%s: %+v", kind, ct)
		}
	}
	// Two macvlans on one NIC, and interface eth1 beside one network, are fine.
	ok := a + "macvlan = \"eno1\"\naddress = \"192.168.1.10/24\"\n" + b + "macvlan = \"eno1\"\naddress = \"192.168.1.11/24\"\n" +
		"[container.c]\nimage = \"x\"\ncommand = [\"/bin/x\"]\nnetworks = [\"lan\"]\ninterface = \"eth1\"\naddress = \"192.168.2.5/24\"\n"
	if _, err := Parse(nets+ok, t.TempDir()); err != nil {
		t.Errorf("%v", err)
	}
}
