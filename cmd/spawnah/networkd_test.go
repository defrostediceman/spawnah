// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// networkdOf gives f a stand-in for systemd-udevd, and returns what reads the
// links of the project that networkd is to leave alone.
func networkdOf(t *testing.T, f *fixture, project string, udevadm func(context.Context, ...string) error) func() []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "control"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.env.root, f.env.lockDir = true, t.TempDir()
	f.env.keepOnBridges = func(context.Context, []network.Card, time.Duration, func(string, ...any)) {}
	f.env.repair = func([]network.Card, func(string, ...any)) {}
	f.env.networkd = network.Networkd{Dir: dir, State: t.TempDir(), Udevadm: udevadm}
	return func() []string {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(dir, "rules.d", "81-spawnah-"+project+".rules"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		var links []string
		for _, m := range regexp.MustCompile(`(?m)^SUBSYSTEM=="net", KERNEL=="(.*)", ENV\{ID_NET_MANAGED_BY\}="spawnah"$`).FindAllStringSubmatch(string(content), -1) {
			links = append(links, m[1])
		}
		slices.Sort(links)
		return links
	}
}

// Whatever unit starts first, udevd is told of every link of the project's
// before that unit makes its own, and a VM starts though udevd cannot be told.
// A VM with no card makes none.
func TestNetworkdIsToldBeforeLinksAreMade(t *testing.T) {
	const spec = `project = "lab"
[network.lan]
subnet = "10.50.0.0/24"
[network.seg]
mode = "switch"
[vm.web]
image = "x"
cards = [{ network = "lan" }, { bridge = "br0" }]
[vm.bare]
image = "x"
[container.app]
image = "x"
networks = ["lan"]
[container.edge]
image = "x"
bridge = "br0"
address = "192.0.2.9/24"
[container.none]
image = "x"
`
	want := []string{
		resource.BridgeName("lab", "lan"), resource.BridgeName("lab", "seg"),
		unit.TapName("lab-web"), resource.ExtraTap("lab", "web", "bridge br0"),
		resource.ExtraTap("lab", "app", "container network lan"), resource.ExtraTap("lab", "edge", "container bridge br0"),
	}
	slices.Sort(want)
	for name, args := range map[string][]string{
		"vm-run":    {"vm-run", "--socket", "/run/spawnah/lab-web/console", "--", "/none"},
		"no card":   {"vm-run", "--socket", "/run/spawnah/lab-bare/console", "--", "/none"},
		"ct-net-up": {"ct-net-up", "--netns", "spawnah-lab-app", "--link", "kind=macvlan,parent=none0,mac=52:54:00:00:00:01,address=192.0.2.9/24"},
		// Refused once udevd has been told, so that it makes no bridge.
		"netd": {"netd", "--bridge", "", "--mode", "switch", "--project", "lab", "--network", "seg"},
	} {
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("as root this would make a namespace")
			}
			f := newFixture(t)
			f.writeSpec(spec)
			f.install()
			reloads := 0
			links := networkdOf(t, f, "lab", func(context.Context, ...string) error { reloads++; return errors.New("no answer") })
			cmdInternal(f.env, args)
			if args[0] == "vm-run" && !strings.Contains(f.out.String(), "/none: no such file") {
				t.Errorf("the VM was not started:\n%s", f.out)
			}
			if name == "no card" {
				if got := links(); got != nil || reloads != 0 {
					t.Errorf("told to leave alone %q with %d reloads, for no link", got, reloads)
				}
				return
			}
			if got := links(); !slices.Equal(got, want) {
				t.Errorf("told to leave alone %q, want %q\n%s", got, want, f.out)
			}
			if reloads != 1 || !strings.Contains(f.out.String(), "no answer") {
				t.Errorf("%d reloads\n%s", reloads, f.out)
			}
		})
	}
}

// refresh and up tell udevd of guests that run already, and put those
// right, though they change nothing, and destroy takes the file away.
func TestNetworkdFollowsTheProject(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\n")
	f.install()
	reloads := 0
	links := networkdOf(t, f, "lab", func(context.Context, ...string) error { reloads++; return nil })
	want := []string{resource.BridgeName("lab", "lan"), unit.TapName("lab-web")}
	var repaired []network.Card
	f.env.repair = func(cards []network.Card, _ func(string, ...any)) { repaired = append(repaired, cards...) }
	for i, name := range []string{"refresh", "up"} {
		repaired = nil
		if code := run(f.env, []string{name, "-f", f.specPath}); code != exitOK {
			t.Fatalf("%s: code %d\n%s", name, code, f.out)
		}
		if got := links(); !slices.Equal(got, want) || reloads != 1 {
			t.Errorf("%d %s: told to leave alone %q with %d reloads, want %q", i, name, got, reloads, want)
		}
		if card := (network.Card{Tap: want[1], Bridge: want[0]}); !slices.Equal(repaired, []network.Card{card}) {
			t.Errorf("%s: put right %+v, want %+v", name, repaired, card)
		}
	}
	if code := run(f.env, []string{"destroy", "-y", "-f", f.specPath}); code != exitOK {
		t.Fatalf("destroy: code %d\n%s", code, f.out)
	}
	if got := links(); got != nil {
		t.Errorf("destroyed: still told to leave alone %q", got)
	}
}

// Links that are there and that udevd does not know for spawnah's, as after an
// update, it looks at again once it has the rules, before the cards on them
// are put right.
func TestNetworkdTakesUpdatesUp(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n")
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=app\nHash=x\nSpec={\"host_link\":{\"tap\":\"lo\",\"parent\":\"br0\"}}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-app.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	var ran []string
	networkdOf(t, f, "lab", func(_ context.Context, args ...string) error { ran = append(ran, strings.Join(args, " ")); return nil })
	f.env.repair = func(cards []network.Card, _ func(string, ...any)) { ran = append(ran, "repair "+cards[0].Tap) }
	code, out, _ := f.do("refresh", "-f", f.specPath)
	if want := []string{"control --reload", "trigger --settle --subsystem-match=net --sysname-match=lo", "repair lo"}; code != exitOK || !slices.Equal(ran, want) {
		t.Errorf("code %d, ran %q, want %q\n%s", code, ran, want, out)
	}
}

// The API's calls that change a project tell udevd too.
func TestNetworkdFollowsTheAPI(t *testing.T) {
	f := apiFixture(t)
	links := networkdOf(t, f, "lb0", func(context.Context, ...string) error { return nil })
	r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "expected_revision": "", "spec": json.RawMessage(`{"network": {"seg": {"mode": "switch"}}}`)})
	if got, want := links(), []string{resource.BridgeName("lb0", "seg")}; errorOf(r) != "" || !slices.Equal(got, want) {
		t.Errorf("Apply: told to leave alone %q, want %q\n%v", got, want, r)
	}
	if r := f.call(1000, "Destroy", map[string]any{"namespace": "lab-a"}); errorOf(r) != "" || links() != nil {
		t.Errorf("Destroy: still told to leave alone %q\n%v", links(), r)
	}
}

// A command that is interrupted has changed something all the same.
func TestNetworkdIsToldWhenInterrupted(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[network.seg]\nmode = \"switch\"\n")
	f.install()
	reloads := 0
	networkdOf(t, f, "lab", func(ctx context.Context, _ ...string) error { reloads++; return ctx.Err() })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.env.besideNetworkd(ctx, "lab")
	if reloads != 1 || strings.Contains(f.out.String(), "canceled") {
		t.Errorf("%d reloads\n%s", reloads, f.out)
	}
}
