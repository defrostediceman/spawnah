// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/apply"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/network"
)

// A network reserves and guards every card of a VM's that is on it, not only
// its first; status shows the first card on one of the spec's networks.
func TestCardsOnNetworks(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[network.san]\nsubnet = \"10.60.0.0/24\"\n" +
		"[vm.web]\nimage = \"x\"\n" +
		"[[vm.web.cards]]\nbridge = \"br0\"\nmac = \"52:54:00:00:00:01\"\n" +
		"[[vm.web.cards]]\nnetwork = \"lan\"\nmac = \"52:54:00:00:00:02\"\nip = \"10.50.0.20\"\n" +
		"[[vm.web.cards]]\nnetwork = \"san\"\nmac = \"52:54:00:00:00:03\"\n")
	f.install()

	got, err := reservedAddresses(f.env.unitDir, "lab", "lan")
	if err != nil || len(got) != 1 || got["52:54:00:00:00:02"] != netip.MustParseAddr("10.50.0.20") {
		t.Errorf("lan reserves %v, %v", got, err)
	}
	if got, err := reservedAddresses(f.env.unitDir, "lab", "san"); err != nil || len(got) != 0 {
		t.Errorf("san reserves %v, %v", got, err)
	}
	for name, mac := range map[string]string{"lan": "52:54:00:00:00:02", "san": "52:54:00:00:00:03"} {
		list, err := guests(f.env.unitDir, "lab", name)
		if err != nil || len(list) != 1 || list[0].MAC != mac || !strings.HasPrefix(list[0].Port, "vt-") {
			t.Errorf("%s guards %v, %v", name, list, err)
		}
	}
	if list, _ := guests(f.env.unitDir, "lab", "lan"); slices.ContainsFunc(list, func(g network.Guest) bool { return g.MAC == "52:54:00:00:00:01" }) {
		t.Error("the card on the host's bridge is guarded as lan's")
	}

	f.out.Reset()
	if code := run(f.env, []string{"status", "-f", f.specPath}); code != exitOK || !strings.Contains(f.out.String(), "vm.web") {
		t.Fatalf("status: code %d\n%s", code, f.out)
	}
	cfg, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	rows := f.env.statusRows(t.Context(), cfg)
	i := slices.IndexFunc(rows, func(r statusRow) bool { return r.ID == "vm.web" })
	if i < 0 || rows[i].MAC != "52:54:00:00:00:02" {
		t.Errorf("status rows: %+v", rows)
	}
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-vm-web.service": true}
	rows = f.env.statusRows(t.Context(), cfg)
	if i := slices.IndexFunc(rows, func(r statusRow) bool { return r.ID == "vm.web" }); i < 0 || rows[i].MAC != "52:54:00:00:00:02" || rows[i].Address != "" {
		t.Errorf("stopped: status rows: %+v", rows)
	}
}

// A switch gives no address to wait for: status shows the first card on a
// network that does, and a VM only on switches its MAC.
func TestStatusSkipsSwitchCards(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.seg]\nmode = \"switch\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n" +
		"[vm.both]\nimage = \"x\"\nnetworks = [\"seg\", \"lan\"]\n" +
		"[vm.cards]\nimage = \"x\"\n" +
		"[[vm.cards.cards]]\nbridge = \"br0\"\nmac = \"52:54:00:00:00:01\"\n" +
		"[[vm.cards.cards]]\nnetwork = \"seg\"\nmac = \"52:54:00:00:00:02\"\n" +
		"[[vm.cards.cards]]\nnetwork = \"lan\"\nmac = \"52:54:00:00:00:03\"\n" +
		"[vm.only]\nimage = \"x\"\n" +
		"[[vm.only.cards]]\nbridge = \"br0\"\nmac = \"52:54:00:00:00:04\"\n" +
		"[[vm.only.cards]]\nnetwork = \"seg\"\nmac = \"52:54:00:00:00:05\"\n")
	f.install()
	cfg, err := config.Load(f.specPath)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]statusRow{}
	for _, r := range f.env.statusRows(t.Context(), cfg) {
		rows[r.Name] = r
	}
	c := cfg.VMs["both"]
	for name, want := range map[string]struct {
		mac     string
		awaited bool
	}{
		"both":  {c.ExtraMACs[0], true},
		"cards": {"52:54:00:00:00:03", true},
		"only":  {"52:54:00:00:00:05", false},
	} {
		if r := rows[name]; r.MAC != want.mac || r.awaited != want.awaited {
			t.Errorf("%s: %+v, want %+v", name, r, want)
		}
	}
}

// A network learns its guests' ports from their units, and only those that go
// to an address on it.
func TestGuestsForwards(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[network.san]\nsubnet = \"10.60.0.0/24\"\n" +
		"[vm.web]\nimage = \"x\"\nports = [\"8443:443\", \"192.0.2.1:53:5353/udp\"]\n" +
		"[[vm.web.cards]]\nnetwork = \"san\"\n" +
		"[[vm.web.cards]]\nnetwork = \"lan\"\nip = \"10.50.0.20\"\n" +
		"[vm.plain]\nimage = \"x\"\nnetworks = [\"lan\"]\n" +
		"[container.dns]\nimage = \"x\"\nnetworks = [\"san\", \"lan\"]\nip = \"10.60.0.30\"\nports = [\"80:80\"]\n")
	f.install()
	for name, want := range map[string][]string{
		"lan": {"192.0.2.1:53/udp to 10.50.0.20:5353", "*:8443/tcp to 10.50.0.20:443"},
		"san": {"*:80/tcp to 10.60.0.30:80"},
	} {
		list, err := guests(f.env.unitDir, "lab", name)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, g := range list {
			for _, p := range g.Forwards {
				got = append(got, p.String())
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s publishes %q, want %q", name, got, want)
		}
	}
}

// A plan shows an edit of ports, and that it restarts nothing.
func TestPlanPorts(t *testing.T) {
	f := newFixture(t)
	const spec = "project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = \"10.50.0.20\"\n"
	f.writeSpec(spec)
	f.install()
	const ports = "ports = [\"8443:443\"]\n"
	f.writeSpec(spec + ports)
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "vm.web  update: ports (nothing is restarted)") || !strings.Contains(out, "Plan: 1 to update.") {
		t.Errorf("code %d\n%s", code, out)
	}
	sd := f.env.systemd.(*fakeState)
	sd.activating = map[string]bool{"spawnah-lab-vm-web.service": true}
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "vm.web  update: ports (nothing is restarted; it is not running yet, and is started)") {
		t.Errorf("activating: code %d\n%s", code, out)
	}
	sd.activating = nil
	// What up refuses a port for, plan says.
	f.env.listening = func() ([]apply.Listener, error) { return []apply.Listener{{Port: 8443}}, nil }
	const taken = "vm.web: ports: a program on the host listens on 8443/tcp, and the guest would take its connections\nhint: publish another port"
	if code, out := f.plan(); code != exitError || !strings.Contains(out, "(nothing is restarted)") || !strings.Contains(out, taken) || !strings.Contains(out, "up would refuse this plan") {
		t.Errorf("taken: code %d\n%s", code, out)
	}
	f.env.listening = nil

	// An image that has moved and a larger disk are said as without ports: the
	// move is still the guest's, and the disk is kept.
	was, now := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	f.writeSpec(spec)
	f.installAs(was)
	f.env.digest = func(context.Context, string, string) (string, error) { return now, nil }
	f.writeSpec(spec + ports)
	const moved = "note: vm.web: x has moved, sha256:aaaaaaaaaaaa to sha256:bbbbbbbbbbbb; the guest upgrades itself"
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "vm.web  update: ports (nothing is restarted)") || !strings.Contains(out, moved) {
		t.Errorf("moved: code %d\n%s", code, out)
	}
	f.writeSpec(spec + ports + "disk = \"40G\"\n")
	if code, out := f.plan(); code != exitChanges || !strings.Contains(out, "vm.web  update: disk (10G to 40G), ports (restarts the VM, disk kept)") || !strings.Contains(out, moved) {
		t.Errorf("a larger disk: code %d\n%s", code, out)
	}
}
