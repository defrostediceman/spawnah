// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// What systemctl show says of a unit, as systemd 262 has it.
const (
	shownRunning     = "ActiveState=active\nSubState=running\nInactiveExitTimestampMonotonic=7763218\nActiveExitTimestampMonotonic=0\nJob=\nResult=success\nExecMainExitTimestampMonotonic=0\n"
	shownEndedItself = "ActiveState=inactive\nSubState=dead\nInactiveExitTimestampMonotonic=3482853\nActiveExitTimestampMonotonic=5643413\nJob=\nResult=success\nExecMainExitTimestampMonotonic=5642469\n"
	shownStopped     = "ActiveState=inactive\nSubState=dead\nInactiveExitTimestampMonotonic=3565255\nActiveExitTimestampMonotonic=10185505\nJob=\nResult=success\nExecMainExitTimestampMonotonic=10196531\n"
	shownNeverUp     = "ActiveState=inactive\nSubState=dead\nInactiveExitTimestampMonotonic=0\nActiveExitTimestampMonotonic=0\nJob=\nResult=success\nExecMainExitTimestampMonotonic=0\n"
	shownQueued      = "ActiveState=inactive\nSubState=dead\nInactiveExitTimestampMonotonic=0\nActiveExitTimestampMonotonic=0\nJob=80\nResult=success\nExecMainExitTimestampMonotonic=0\n"
	shownCrashed     = "ActiveState=activating\nSubState=auto-restart\nInactiveExitTimestampMonotonic=3827997\nActiveExitTimestampMonotonic=3825989\nJob=\nResult=exit-code\nExecMainExitTimestampMonotonic=3825670\n"
	shownBetween     = "ActiveState=activating\nSubState=auto-restart\nInactiveExitTimestampMonotonic=4332173\nActiveExitTimestampMonotonic=4331644\nJob=\nResult=success\nExecMainExitTimestampMonotonic=4331262\n"
	shownMaxUptime   = "ActiveState=activating\nSubState=auto-restart\nInactiveExitTimestampMonotonic=4850355\nActiveExitTimestampMonotonic=4832065\nJob=\nResult=timeout\nExecMainExitTimestampMonotonic=4849738\n"
	shownStarting    = "ActiveState=activating\nSubState=start-pre\nInactiveExitTimestampMonotonic=3710607\nActiveExitTimestampMonotonic=0\nJob=17\nResult=success\nExecMainExitTimestampMonotonic=0\n"
	shownBackOff     = "ActiveState=activating\nSubState=auto-restart\nNRestarts=5\nInactiveExitTimestampMonotonic=23855269\nActiveExitTimestampMonotonic=23854929\nJob=\nResult=success\nExecMainExitTimestampMonotonic=23854693\n"
	// Caught at its fifth try, of which none came up.
	shownNeverComesUp = "ActiveState=activating\nSubState=start-pre\nNRestarts=4\nInactiveExitTimestampMonotonic=9939941628\nActiveExitTimestampMonotonic=0\nJob=17\nResult=success\nExecMainExitTimestampMonotonic=0\n"
	// The two after a network that would not start: the restart's job has failed.
	shownStranded      = "ActiveState=activating\nSubState=auto-restart-queued\nNRestarts=1\nInactiveExitTimestampMonotonic=9502272\nActiveExitTimestampMonotonic=9502032\nJob=\nResult=success\nExecMainExitTimestampMonotonic=9501757\n"
	shownStrandedCrash = "ActiveState=activating\nSubState=auto-restart-queued\nNRestarts=1\nInactiveExitTimestampMonotonic=9508409\nActiveExitTimestampMonotonic=9508139\nJob=\nResult=exit-code\nExecMainExitTimestampMonotonic=9507852\n"
	// And one that waits for its network to have started.
	shownRestartQueued = "ActiveState=activating\nSubState=auto-restart-queued\nNRestarts=1\nInactiveExitTimestampMonotonic=38119487\nActiveExitTimestampMonotonic=38118866\nJob=393\nResult=success\nExecMainExitTimestampMonotonic=38117760\n"
	shownUnitFailed    = "ActiveState=failed\nSubState=failed\nInactiveExitTimestampMonotonic=3062263\nActiveExitTimestampMonotonic=0\nJob=\nResult=exit-code\nExecMainExitTimestampMonotonic=3809965\n"
)

const checkSpec = `
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[network.spare]
subnet = "10.51.0.0/24"

[vm.web]
image = "x"
networks = ["lan"]

[vm.once]
image = "x"
restart = "never"

[vm.manual]
image = "x"
autostart = false
networks = ["spare"]

[vm.run1]
image = "x"
ephemeral = true
max_uptime = "2h"
healthy_status = "ready"

[vm.keep]
image = "x"
restart = "always"
`

// stopped is shown, of a unit waiting to be started again, once systemctl stop
// has stopped it: the times are its last run's.
func stopped(shown string) string {
	return strings.NewReplacer("ActiveState=activating", "ActiveState=inactive", "SubState=auto-restart-queued", "SubState=dead", "SubState=auto-restart", "SubState=dead").Replace(shown)
}

// lastUp is shownNeverComesUp, of a unit that was up until then.
func lastUp(until string) string {
	return strings.Replace(shownNeverComesUp, "ActiveExitTimestampMonotonic=0", "ActiveExitTimestampMonotonic="+until, 1)
}

func checkFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.env.root = true
	f.writeSpec(checkSpec)
	f.install()
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=app\nHash=x\nSpec={\"restart\":\"on-failure\"}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-app.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	sd := f.env.systemd.(*fakeState)
	sd.detail = map[string]string{}
	// up never enables one that is started by hand.
	sd.disabled = map[string]bool{"spawnah-lab-vm-manual.service": true}
	t.Chdir(t.TempDir())
	return f
}

func TestStatusCheck(t *testing.T) {
	const net, spare, web, once, manual, run1, keep, app = "spawnah-lab-net-lan.service", "spawnah-lab-net-spare.service", "spawnah-lab-vm-web.service",
		"spawnah-lab-vm-once.service", "spawnah-lab-vm-manual.service", "spawnah-lab-vm-run1.service", "spawnah-lab-vm-keep.service", "spawnah-lab-ct-app.service"
	for _, c := range []struct {
		name     string
		detail   map[string]string
		disabled []string
		// want is each line's start and what else it holds, or nothing.
		want [][2]string
	}{
		{name: "all well"},
		{name: "stopped with stop or down", detail: map[string]string{web: shownStopped, app: shownNeverUp}, disabled: []string{web, app}},
		{name: "stopped with systemctl", detail: map[string]string{web: shownStopped, app: shownStopped}},
		{name: "started by hand", detail: map[string]string{manual: shownNeverUp, spare: shownStopped}},
		{name: "between runs", detail: map[string]string{run1: shownBetween}},
		{name: "a container's first restarts", detail: map[string]string{app: strings.Replace(shownBackOff, "NRestarts=5", "NRestarts=4", 1)}},
		{name: "stopped between runs", detail: map[string]string{run1: stopped(shownBetween), keep: stopped(shownBetween), web: stopped(shownCrashed)}},
		{name: "stopped with its restart not carried out", detail: map[string]string{run1: stopped(shownStranded), keep: stopped(shownStranded), web: stopped(shownStrandedCrash), app: stopped(shownStranded)}},
		{name: "a restart queued", detail: map[string]string{run1: shownRestartQueued, keep: shownRestartQueued, app: shownRestartQueued}},
		{name: "ended by max_uptime", detail: map[string]string{run1: shownMaxUptime}},
		{name: "starting", detail: map[string]string{web: shownStarting, app: shownQueued}},
		{name: "starting again, for the second time", detail: map[string]string{web: strings.Replace(shownNeverComesUp, "NRestarts=4", "NRestarts=2", 1), app: strings.Replace(shownNeverComesUp, "NRestarts=4", "NRestarts=2", 1)}},
		{name: "starting again, as often before", detail: map[string]string{run1: lastUp("9849941628"), keep: lastUp("9849941628"), app: lastUp("9849941628")}},
		{name: "a network that is tried again", detail: map[string]string{net: shownNeverComesUp}},
		{name: "finished", detail: map[string]string{once: shownEndedItself, app: shownEndedItself}},

		{name: "failed", detail: map[string]string{web: shownUnitFailed, manual: shownUnitFailed},
			want: [][2]string{{"lab/vm.manual is not up", manual}, {"lab/vm.web is not up", web}}},
		{name: "crashing", detail: map[string]string{app: shownCrashed, web: shownMaxUptime},
			want: [][2]string{{"lab/container.app failed (exit-code) and is waiting to be started again", app}, {"lab/vm.web failed (timeout)", web}}},
		{name: "never comes up", detail: map[string]string{web: shownNeverComesUp, app: shownNeverComesUp},
			want: [][2]string{{"lab/container.app keeps failing to start (4 restarts since it was last started)", app}, {"lab/vm.web keeps failing to start (4 restarts", web}}},
		{name: "comes up no more", detail: map[string]string{web: lastUp("9539941628"), run1: lastUp("9539941628")},
			want: [][2]string{{"lab/vm.run1 keeps failing to start", run1}, {"lab/vm.web keeps failing to start", web}}},
		{name: "never started", detail: map[string]string{web: shownNeverUp, app: shownNeverUp},
			want: [][2]string{{"lab/container.app should start at boot", app}, {"lab/vm.web should start at boot", web}}},
		{name: "powered itself off", detail: map[string]string{web: shownEndedItself},
			want: [][2]string{{"lab/vm.web has powered itself off", "spawnah stop lab/vm.web"}}},
		{name: "network down under a VM", detail: map[string]string{net: shownStopped, web: shownStopped},
			want: [][2]string{{"lab/network.lan is down, and needed by vm.web; see", net}}},
		{name: "network down under a VM started by hand", detail: map[string]string{spare: shownStopped, manual: shownRunning},
			want: [][2]string{{"lab/network.spare is down, and needed by vm.manual; see", spare}}},
		{name: "a VM restarted often", detail: map[string]string{run1: shownBackOff, keep: shownBackOff}},
		{name: "a container held back", detail: map[string]string{app: shownBackOff},
			want: [][2]string{{"lab/container.app keeps ending (5 restarts since it was last started) and is held back", app}}},
		{name: "restarts not carried out", detail: map[string]string{web: shownStrandedCrash, manual: shownStranded, run1: shownStranded, keep: shownStranded, app: shownStranded, spare: shownStranded},
			want: [][2]string{{"lab/container.app is down: its restart could not be carried out", "spawnah start lab/container.app"},
				{"lab/network.spare is down: its restart could not be carried out; it", "systemctl start " + spare},
				{"lab/vm.keep is down: its restart could not be carried out", "spawnah start lab/vm.keep"},
				{"lab/vm.manual is down: its restart could not be carried out", "spawnah start lab/vm.manual"},
				{"lab/vm.run1 is down: its restart could not be carried out", "spawnah start lab/vm.run1"},
				{"lab/vm.web is down: its restart could not be carried out", "spawnah start lab/vm.web"}}},
		{name: "network down with its VMs", detail: map[string]string{net: shownStopped, web: shownStopped}, disabled: []string{net, web}},
	} {
		f := checkFixture(t)
		sd := f.env.systemd.(*fakeState)
		sd.stopped, sd.failed = map[string]bool{}, map[string]bool{}
		for u, shown := range c.detail {
			sd.detail[u] = shown
			sd.stopped[u] = strings.HasPrefix(shown, "ActiveState=inactive")
			sd.failed[u] = strings.HasPrefix(shown, "ActiveState=failed")
		}
		for _, u := range c.disabled {
			sd.disabled[u] = true
		}
		code, out, _ := f.do("status", "--check")
		var lines []string
		if out != "" {
			lines = strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		}
		wantCode := exitOK
		if len(c.want) > 0 {
			wantCode = exitChanges
		}
		if code != wantCode || len(lines) != len(c.want) {
			t.Errorf("%s: code %d, not %d\n%s", c.name, code, wantCode, out)
			continue
		}
		for i, w := range c.want {
			if !strings.HasPrefix(lines[i], w[0]) || !strings.Contains(lines[i], w[1]) {
				t.Errorf("%s: %q, not %q", c.name, lines[i], w)
			}
		}
	}
}

func TestStatusCheckTrouble(t *testing.T) {
	f := checkFixture(t)
	now := time.Now()
	f.writeTrouble("run1", trouble{Since: now.Add(-time.Hour), Last: now, Error: "no report"})
	if code, out, _ := f.do("status", "--check"); code != exitChanges || !strings.HasPrefix(out, "lab/vm.run1 has been in trouble since") || strings.Count(out, "\n") != 1 {
		t.Errorf("in trouble: code %d\n%s", code, out)
	}
	// It is not tried again once its restart could not be carried out.
	sd := f.env.systemd.(*fakeState)
	const run1 = "spawnah-lab-vm-run1.service"
	sd.detail[run1] = shownStranded
	if code, out, _ := f.do("status", "--check"); code != exitChanges || !strings.HasPrefix(out, "lab/vm.run1 is down: its restart") || strings.Count(out, "\n") != 1 {
		t.Errorf("in trouble, its restart not carried out: code %d\n%s", code, out)
	}
	delete(sd.detail, run1)
	// Stopped, it is not started again, however it went before: systemd
	// remembers how its commands ended.
	sd.stopped, sd.disabled[run1] = map[string]bool{run1: true}, true
	sd.health = map[string]string{run1: shownFailing}
	if code, out, _ := f.do("status", "--check"); code != exitOK || out != "" {
		t.Errorf("stopped: code %d\n%s", code, out)
	}
}

// Not having been able to look is an error, never a clean bill of health.
func TestStatusCheckUnread(t *testing.T) {
	f := checkFixture(t)
	f.env.root = false
	if err := os.MkdirAll(filepath.Join(f.env.dataRoot, resource.DataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.env.dataRoot, resource.ProjectDir("lab")), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := f.do("status", "--check")
	if code != exitError || !strings.Contains(out, "could not check all of: lab/vm.run1\nhint: run it with sudo") {
		t.Errorf("trouble unread: code %d\n%s", code, out)
	}
	sd := f.env.systemd.(*fakeState)
	sd.detail["spawnah-lab-vm-web.service"] = ""
	if code, out, _ := f.do("status", "--check"); code != exitError || !strings.Contains(out, "lab/vm.run1, lab/vm.web") {
		t.Errorf("systemd unasked: code %d\n%s", code, out)
	}
	sd.failed = map[string]bool{"spawnah-lab-vm-once.service": true}
	if code, out, _ := f.do("status", "--check"); code != exitChanges || !strings.Contains(out, "lab/vm.once is not up") || !strings.Contains(out, "could not check all of") {
		t.Errorf("and something wrong: code %d\n%s", code, out)
	}
}

func TestStatusCheckJSON(t *testing.T) {
	f := checkFixture(t)
	type result struct {
		Project   string
		Resources []statusRow
		Unchecked []string
	}
	check := func(args ...string) (int, result) {
		t.Helper()
		code, out, _ := f.do(append([]string{"status", "--check", "--json"}, args...)...)
		var r result
		if err := json.Unmarshal([]byte(out), &r); err != nil || r.Resources == nil || r.Unchecked == nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return code, r
	}
	if code, r := check(); code != exitOK || len(r.Resources) != 0 {
		t.Errorf("all well: code %d, %+v", code, r)
	}
	f.env.systemd.(*fakeState).failed = map[string]bool{"spawnah-lab-vm-web.service": true}
	if code, r := check(); code != exitChanges || len(r.Resources) != 1 || r.Resources[0].ID != "vm.web" || r.Resources[0].Project != "lab" ||
		r.Resources[0].State != "failed" || len(r.Resources[0].Notes) != 1 {
		t.Errorf("host-wide: code %d, %+v", code, r)
	}

	// Of one spec, what up has not made is wrong too, and labels pick.
	f.writeSpec(checkSpec + "[vm.new]\nimage = \"x\"\nlabels = { role = \"db\" }\n")
	code, r := check("-f", f.specPath)
	if code != exitChanges || r.Project != "lab" || len(r.Resources) != 2 || r.Resources[0].ID != "vm.new" || r.Resources[1].ID != "vm.web" ||
		!strings.Contains(r.Resources[0].Notes[0], "vm.new has not been made on this host") {
		t.Errorf("of the spec: code %d, %+v", code, r)
	}
	if code, r := check("-f", f.specPath, "-l", "role=db"); code != exitChanges || len(r.Resources) != 1 || r.Resources[0].ID != "vm.new" {
		t.Errorf("with -l: code %d, %+v", code, r)
	}
}

// A container that is to have an address from a DHCP server shows the one it
// has now, and is wrong while it runs with none.
func TestStatusOfALease(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[container.cam]\nimage = \"x\"\nmacvlan = \"eno1.20\"\naddress = \"dhcp\"\n")
	f.install()
	sd := f.env.systemd.(*fakeState)
	const unit = "spawnah-lab-ct-cam.service"
	sd.detail = map[string]string{unit: shownRunning}
	var lease ctnet.Lease
	var none error
	f.env.lease = func(_ context.Context, netns, ifname string) (ctnet.Lease, error) {
		if netns != "spawnah-lab-cam" || ifname != "eth0" {
			t.Errorf("asked for %s of %s", ifname, netns)
		}
		return lease, none
	}
	row := func(want string) {
		t.Helper()
		if _, out, _ := f.do("status"); !strings.Contains(strings.Join(strings.Fields(out), " "), "container.cam "+want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	check := func(want int) {
		t.Helper()
		code, out, _ := f.do("status", "--check")
		if code != want || (want != exitOK) != strings.Contains(out, "lab/container.cam has no address from its DHCP server; see why with: journalctl -e -u spawnah-dhcp@lab-cam.service") {
			t.Errorf("code %d, not %d:\n%s", code, want, out)
		}
	}
	row("active - no lease yet")
	check(exitChanges)
	none = os.ErrNotExist
	row("active - no lease yet")
	check(exitChanges)
	lease.Address, none = netip.MustParsePrefix("192.168.20.7/24"), nil
	row("active - 192.168.20.7")
	check(exitOK)
	if code, out := f.plan(); code != exitOK {
		t.Errorf("a plan after up: code %d\n%s", code, out)
	}
	sd.detail[unit], sd.stopped = shownStopped, map[string]bool{unit: true}
	row("inactive - mac ")
	check(exitOK)

	if _, out, _ := f.do("config", "-f", f.specPath); !strings.Contains(out, `address = "dhcp"`) {
		t.Errorf("config:\n%s", out)
	}
}
