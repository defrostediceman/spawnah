// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

const portNet = "[network.lan]\nsubnet = \"10.50.0.0/24\"\n"

func portGuest(name, ip, ports string) string {
	return fmt.Sprintf("[vm.%s]\nimage = \"x\"\nnetworks = [\"lan\"]\nip = %q\nports = [%s]\n", name, ip, ports)
}

// An edit of ports alone is written into the guest's unit, and restarts
// neither it nor its network.
func TestPortsRestartNothing(t *testing.T) {
	f := newFixture(t)
	var asked []string
	f.a.Published = func(_ context.Context, project, network string, ports map[string][]string) error {
		asked = append(asked, fmt.Sprint(project, " ", network, " ", ports))
		return hint.New("not published", "look")
	}
	spec := "project = \"lab\"\n" + portNet
	f.converge(spec + portGuest("web", "10.50.0.20", ""))
	if len(asked) != 0 {
		t.Errorf("asked after no ports: %v", asked)
	}
	unitFile := filepath.Join(f.unitDir, "spawnah-lab-vm-web.service")
	was := read(t, unitFile)
	builds := f.builds
	f.converge(spec + portGuest("web", "10.50.0.20", `"8443:443"`))
	if got := strings.Join(f.sd.calls, ", "); got != "reload" || f.builds != builds {
		t.Errorf("systemd calls: %s; %d disks built", got, f.builds-builds)
	}
	if want := "lab lan map[10.50.0.20:[8443:443]]"; len(asked) != 1 || asked[0] != want {
		t.Errorf("asked %q, want %q", asked, want)
	}
	if now := read(t, unitFile); !strings.Contains(now, `"ports":["8443:443"]`) || strings.Count(now, "\n") != strings.Count(was, "\n") {
		t.Errorf("the unit:\n%s", now)
	}
	if x := f.existing(); x[0].Edited || x[1].Edited {
		t.Error("a unit counts as changed by hand")
	}
	if again := f.converge(spec + portGuest("web", "10.50.0.20", `"8443:443/tcp"`)); len(again) != 0 {
		t.Errorf("applying twice is not a no-op: %+v", again)
	}
	// One kept from boot is enabled, and not restarted either.
	kept := f.existing()
	for i := range kept {
		kept[i].Disabled = kept[i].Kind == resource.KindVM
	}
	f.sd.calls = nil
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(parsed(t, portGuest("web", "10.50.0.20", `"8443:443", "80:80"`))), kept)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sd.calls, ", "); got != "reload, enable spawnah-lab-vm-web.service" {
		t.Errorf("kept from boot: systemd calls: %s", got)
	}
	// One that is activating, between two runs or in its credential command, is
	// not active yet. It may be by now, so it is started and not restarted.
	activating := f.existing()
	for i := range activating {
		activating[i].Active = activating[i].Kind != resource.KindVM
	}
	f.sd.calls = nil
	builds = f.builds
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(parsed(t, portGuest("web", "10.50.0.20", `"8443:443"`))), activating)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.sd.calls, ", "); got != "reload, enable spawnah-lab-vm-web.service, start spawnah-lab-vm-web.service" || f.builds != builds {
		t.Errorf("activating: systemd calls: %s; %d disks built", got, f.builds-builds)
	}
	if !strings.Contains(read(t, unitFile), `"ports":["8443:443"]`) {
		t.Error("activating: the new ports are not on record")
	}
	f.converge(spec + portGuest("web", "10.50.0.20", `"8443:443", "80:80"`))
	// One systemd would not take up is left as it was, to be planned again.
	f.sd.failOn = "reload"
	c, err := config.Parse(spec+portGuest("web", "10.50.0.20", ""), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing())); err == nil {
		t.Error("a failed reload is no error")
	}
	if !strings.Contains(read(t, unitFile), `"ports":["80:80","8443:443"]`) {
		t.Error("the old ports are not on record")
	}
}

// A port that another guest or a program on the host has is refused before
// anything is changed.
func TestPortsTaken(t *testing.T) {
	f := newFixture(t)
	listens := []Listener{{Port: 22}, {Port: 53, UDP: true, Addr: netip.MustParseAddr("192.0.2.1")}}
	f.a.Listening = func() ([]Listener, error) { return listens, nil }
	other, err := config.Parse("project = \"other\"\n"+strings.ReplaceAll(portNet, "10.50", "10.60")+portGuest("web", "10.60.0.20", `"192.0.2.1:8443:443"`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resource.FromConfig(other) {
		if r.Kind != resource.KindNetwork {
			file := unit.Render(r, f.a.Unit)
			if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	try := func(ports string) error {
		c, err := config.Parse("project = \"lab\"\n"+portNet+portGuest("web", "10.50.0.20", ports), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		f.sd.calls = nil
		err = f.a.Apply(context.Background(), plan.Diff(resource.FromConfig(c), f.existing()))
		if err != nil && len(f.sd.calls) > 0 {
			t.Errorf("%s: refused after %v", ports, f.sd.calls)
		}
		return err
	}
	for ports, want := range map[string]string{
		`"8443:443"`:            "vm.web: ports: 8443/tcp on the host is published for vm.web of project other",
		`"192.0.2.1:8443:80"`:   "published for vm.web of project other",
		`"22:22"`:               "a program on the host listens on 22/tcp",
		`"192.0.2.7:22:22"`:     "a program on the host listens on 192.0.2.7:22/tcp",
		`"53:53/udp"`:           "a program on the host listens on 53/udp",
		`"192.0.2.1:53:53/udp"`: "a program on the host listens on 192.0.2.1:53/udp",
	} {
		if err := try(ports); err == nil || !strings.Contains(err.Error(), want) || hint.Of(err) == "" {
			t.Errorf("%s: got %v, want %q", ports, err, want)
		}
	}
	if err := try(`"192.0.2.7:8443:443", "8443:443/udp", "192.0.2.7:53:53/udp", "53:53"`); err != nil {
		t.Errorf("ports nothing has: %v", err)
	}
	// A port the guest has now is not looked for again, but one on more of the
	// host's addresses, one its network no longer publishes, and one taken
	// over from another guest are.
	up := true
	f.a.Published = func(ctx context.Context, project, network string, ports map[string][]string) error {
		if ctx.Err() == nil {
			t.Error("waited for ports before anything was changed")
		}
		if got := fmt.Sprintf("%s %s %v", project, network, ports); !strings.HasPrefix(got, "lab lan map[10.50.0.20:[") {
			t.Errorf("asked after %s", got)
		}
		if up {
			return nil
		}
		return errors.New("down")
	}
	listens = append(listens, Listener{Port: 53})
	check := func(what, spec, want string) {
		t.Helper()
		actions := plan.Diff(resource.FromConfig(parsed(t, spec)), f.existing())
		if err := portsRefused(f.a, actions); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", what, err, want)
		}
	}
	const mine = `"192.0.2.7:8443:443", "53:53"`
	check("its own", portGuest("web", "10.50.0.20", mine+`, "80:80"`), "")
	check("its own, to another port of the guest's", portGuest("web", "10.50.0.20", `"53:54"`), "")
	check("its own, on one address of all", portGuest("web", "10.50.0.20", `"192.0.2.7:53:53"`), "")
	check("on every address, from one", portGuest("web", "10.50.0.20", `"53:53/udp"`), "listens on 53/udp")
	check("another guest's before", portGuest("web", "10.50.0.20", "")+portGuest("web2", "10.50.0.21", `"53:53"`), "vm.web2: ports: a program on the host listens on 53/tcp")
	const both = `, "22:22"`
	check("two of them", portGuest("web", "10.50.0.20", `"8443:443"`+both), "22/tcp, and the guest would take its connections; vm.web: ports: 8443/tcp on the host is published")
	up = false
	check("its own, with the network down", portGuest("web", "10.50.0.20", mine+`, "80:80"`), "listens on 53/tcp")

	// Anyone but root cannot see that a port is the guest's already.
	f.a.Unprivileged = true
	f.a.Published = func(context.Context, string, string, map[string][]string) error {
		t.Error("asked after rules only root can read")
		return nil
	}
	c := &checks{a: f.a}
	c.ports(context.Background(), plan.Diff(resource.FromConfig(parsed(t, portGuest("web", "10.50.0.20", mine+both))), f.existing()))
	if len(c.problems) != 1 || !strings.Contains(c.problems[0].Error(), "vm.web: ports: a program on the host listens on 22/tcp") ||
		len(c.skipped) != 1 || c.skipped[0].ID != "vm.web" || !strings.HasPrefix(c.skipped[0].What, "whether 53/tcp on the host") {
		t.Errorf("without root: %v; skipped %v", c.problems, c.skipped)
	}
}

func portsRefused(a *Applier, actions []plan.Action) error {
	c := &checks{a: a}
	c.ports(context.Background(), actions)
	if len(c.problems) == 0 {
		return nil
	}
	return &Refused{c.problems}
}

// The program of a container on the host's network is one on the host until
// the container has gone from there, and the hint says so.
func TestPortsOfAContainerThatMoves(t *testing.T) {
	f := newFixture(t)
	f.a.Listening = func() ([]Listener, error) { return []Listener{{Port: 8080}}, nil }
	const web, other = "[container.web]\nimage = \"x\"\n", "[container.other]\nimage = \"x\"\n"
	const own = "networks = [\"lan\"]\nip = \"10.50.0.20\"\nports = [\"8080:80\"]\n"
	existing := func(spec string, active bool) []host.Existing {
		var out []host.Existing
		for _, r := range resource.FromConfig(parsed(t, spec)) {
			out = append(out, host.Existing{Project: r.Project, Kind: r.Kind, Name: r.Name, Hash: r.Hash, Spec: r.SpecJSON(),
				Active: active, UnitPath: "/etc/systemd/system/" + r.UnitName()})
		}
		return out
	}
	for _, tc := range []struct {
		name, was, want string
		active          bool
		stop            string
	}{
		{"moved", web, web + own, true, "systemctl stop spawnah-lab-ct-web.service;"},
		{"deleted", other, web + own, true, "systemctl stop spawnah-lab-ct-other.service;"},
		{"stopped", web, web + own, false, ""},
		{"stays", web + own + other, web + own + "command = [\"y\"]\n" + other + "command = [\"y\"]\n", true, ""},
	} {
		err := portsRefused(f.a, plan.Diff(resource.FromConfig(parsed(t, tc.want)), existing(tc.was, tc.active)))
		h := hint.Of(err)
		if err == nil || strings.Contains(h, "systemctl stop") != (tc.stop != "") || !strings.Contains(h, tc.stop) || !strings.Contains(h, "ss -lntup") {
			t.Errorf("%s: %v; hint %q", tc.name, err, h)
		}
	}
}

func parsed(t *testing.T, spec string) *config.Config {
	t.Helper()
	c, err := config.Parse("project = \"lab\"\n"+portNet+spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListening(t *testing.T) {
	dir := t.TempDir()
	const head = "  sl  local_address rem_address   st tx_queue rx_queue\n"
	for name, content := range map[string]string{
		"tcp": head + "   0: 00000000:0016 00000000:0000 0A 00000000:00000000\n" +
			"   1: 0100007F:0277 00000000:0000 0A 00000000:00000000\n" +
			"   2: 010200C0:01BB 00000000:0000 0A 00000000:00000000\n" +
			"   3: 010200C0:8000 090200C0:01BB 01 00000000:00000000\n",
		"tcp6": head + "   0: 00000000000000000000000000000000:1F90 00000000000000000000000000000000:0000 0A 0\n" +
			"   1: 00000000000000000000000001000000:0277 00000000000000000000000000000000:0000 0A 0\n" +
			"   2: 0000000000000000FFFF0000010200C0:1F91 00000000000000000000000000000000:0000 0A 0\n",
		"udp": head + "   0: 3500007F:0035 00000000:0000 07 00000000:00000000\n   1: 00000000:14E9 00000000:0000 07 00000000:00000000\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := listening(dir)
	lan := netip.MustParseAddr("192.0.2.1")
	want := []Listener{{Port: 22}, {Addr: lan, Port: 443}, {Port: 8080}, {Addr: lan, Port: 8081}, {Port: 5353, UDP: true}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("listening = %v, %v, want %v", got, err, want)
	}
}
