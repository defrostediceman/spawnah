// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestPorts(t *testing.T) {
	const nets = "project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[network.quiet]\nsubnet = \"10.51.0.0/24\"\nmode = \"isolated\"\n" +
		"[network.out]\nsubnet = \"10.52.0.0/24\"\nmode = \"routed\"\n[network.seg]\nmode = \"switch\"\n[network.noway]\nsubnet = \"10.53.0.0/24\"\ndefault_route = false\n"
	vm := func(ports string) string {
		return nets + "[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.50.0.20\"\nports = " + ports + "\n"
	}
	ct := func(ports string) string {
		return "[container.dns]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.50.0.30\"\nports = " + ports + "\n"
	}
	c, err := Parse(vm(`["8443:443", "192.0.2.1:5353:53/udp", "0.0.0.0:80:80/tcp"]`)+ct(`["192.0.2.2:5353:53/udp", "80:53/udp", "5353:53"]`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Written one way, in one order: neither is a change to a guest.
	if got := c.VMs["web"].Ports; !slices.Equal(got, []string{"192.0.2.1:5353:53/udp", "80:80", "8443:443"}) {
		t.Errorf("vm ports = %q", got)
	}
	if got := c.Containers["dns"].Ports; !slices.Equal(got, []string{"192.0.2.2:5353:53/udp", "5353:53", "80:53/udp"}) {
		t.Errorf("container ports = %q", got)
	}
	// They go to the first card that has an ip.
	if _, err := Parse(nets+"[vm.web]\nimage = \"x\"\nports = [\"1:1\"]\n[[vm.web.cards]]\nnetwork = \"quiet\"\n[[vm.web.cards]]\nnetwork = \"lan\"\nip = \"10.50.0.20\"\n", t.TempDir()); err != nil {
		t.Errorf("cards: %v", err)
	}

	// So many on a network, whichever of its guests they are for.
	many := func(from, n int) string {
		var out []string
		for i := range n {
			out = append(out, fmt.Sprintf(`"%d:80"`, from+i))
		}
		return "[" + strings.Join(out, ", ") + "]"
	}
	if _, err := Parse(vm(many(1000, MaxPorts-1))+ct(many(2000, 1)), t.TempDir()); err != nil {
		t.Errorf("%d ports: %v", MaxPorts, err)
	}

	on := func(net, ip string) string {
		return nets + "[vm.web]\nimage = \"x\"\nnetworks = [\"" + net + "\"]\n" + ip + "ports = [\"8443:443\"]\n"
	}
	for in, want := range map[string]string{
		vm(`["443"]`):                                         `want "HOSTPORT:PORT"`,
		vm(`["0:443"]`):                                       `"0" is not a port`,
		vm(`["8443:0"]`):                                      `"0" is not a port`,
		vm(`["65536:443"]`):                                   `"65536" is not a port`,
		vm(`["+80:443"]`):                                     `"+80" is not a port`,
		vm(`["8443:https"]`):                                  `"https" is not a port`,
		vm(`["8443:"]`):                                       `"" is not a port`,
		vm(`["8000-8010:80"]`):                                "ranges are not supported",
		vm(`["8443:443/sctp"]`):                               "want tcp or udp",
		vm(`["8443:443/"]`):                                   "want tcp or udp",
		vm(`["[::1]:8443:443"]`):                              "only IPv4",
		vm(`["2001:db8::1:8443:443"]`):                        "only IPv4",
		vm(`["host.example:8443:443"]`):                       "is not an IPv4 address",
		vm(`["127.0.0.1:8443:443"]`):                          "loopback",
		vm(`["224.0.0.1:8443:443"]`):                          "is not an address of a host's",
		vm(`["8443:443", "8443:80"]`):                         "vm.web: ports: 8443/tcp on the host is there twice",
		vm(`["8443:443", "192.0.2.1:8443:1"]`):                "on the host is there twice",
		vm(`["8443:443"]`) + ct(`["192.0.2.1:8443:443"]`):     "container.dns: ports: 192.0.2.1:8443/tcp on the host is also vm.web's",
		vm(many(1000, MaxPorts)) + ct(many(2000, 1)):          "network.lan: its guests have 129 ports published; at most 128 on one network",
		on("lan", ""):                                         "set ip",
		on("quiet", "ip = \"10.51.0.20\"\n"):                  "network quiet is isolated",
		on("out", "ip = \"10.52.0.20\"\n"):                    "network out is routed",
		on("seg", ""):                                         "set ip",
		on("noway", "ip = \"10.53.0.20\"\n"):                  "default_route = false",
		nets + "[vm.web]\nimage = \"x\"\nports = [\"1:1\"]\n": "set ip",
		nets + ct(`["1:1"]`) + "interface = \"eno1\"\naddress = \"192.0.2.5/24\"\ngateway = \"192.0.2.254\"\n": "with gateway",
		nets + "[container.a]\nimage = \"x\"\nports = [\"1:1\"]\n":                                             "set ip",
	} {
		if _, err := Parse(in, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q:\n%s\ngot %v", want, strings.TrimPrefix(in, nets), err)
		}
	}
}
