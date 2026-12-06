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
root = "roots/mqtt"
command = ["/usr/sbin/mosquitto", "-c", "/etc/m.conf"]
binds = ["conf/m.conf:/etc/m.conf:ro", "/var/lib/mqtt:/data"]
env = { LANG = "C.UTF-8" }
capabilities = ["CAP_NET_RAW"]
memory = "256M"
cpus = 0.5
restart = "always"
[container.mqtt.credentials]
token = "token"
`
	c, err := Parse(spec, dir)
	if err != nil {
		t.Fatal(err)
	}
	ct := c.Containers["mqtt"]
	if ct.Root != filepath.Join(dir, "roots/mqtt") || ct.Restart != "" || !ct.Starts() ||
		ct.Binds[0] != filepath.Join(dir, "conf/m.conf")+":/etc/m.conf:ro" || ct.Binds[1] != "/var/lib/mqtt:/data" ||
		ct.Credentials["token"] != filepath.Join(dir, "token") {
		t.Errorf("container = %+v", ct)
	}
	base := "project = \"lab\"\n[container.a]\nroot = \"/r\"\ncommand = [\"/bin/x\"]\n"
	for in, want := range map[string]string{
		"project = \"lab\"\n[container.a]\ncommand = [\"/bin/x\"]\n": "root is required",
		"project = \"lab\"\n[container.a]\nroot = \"/r\"\n":          "command is required",
		strings.Replace(base, "/bin/x", "x", 1):                      "a full path inside the container",
		strings.Replace(base, "/r", "/", 1):                          "a directory other than /",
		strings.Replace(base, "/r", "/my root", 1):                   "a directory other than /",
		base + "binds = [\"/a\"]\n":                                  `want "HOST:CONTAINER"`,
		base + "binds = [\"/a:b\"]\n":                                "the second a full path",
		base + "binds = [\"/a:/b:rw\"]\n":                            `want "HOST:CONTAINER"`,
		base + "binds = [\"/a:/b\", \"/c:/b\"]\n":                    "/b is mounted on twice",
		base + "binds = [\"/a:/\"]\n":                                "not onto /, /proc",
		base + "binds = [\"/a:/proc/x\"]\n":                          "not onto /, /proc",
		base + "user = \"Bad User\"\n":                               "a user name or number",
		base + "capabilities = [\"NET_RAW\"]\n":                      "a name such as CAP_NET_RAW",
		base + "memory = \"1M\"\n":                                   "at least 16M",
		base + "cpus = -1.0\n":                                       "from 0.01 up",
		base + "restart = \"sometimes\"\n":                           "want always, on-failure or never",
		base + "depends_on = [\"a\"]\n":                              "container.a: depends_on names itself",
		base + "env = { \"A-B\" = \"x\" }\n":                         "env.A-B",
		base + "[vm.a]\nimage = \"x\"\n":                             "vm.a has the name",
	} {
		if _, err := Parse(in, dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}
