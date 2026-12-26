// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// checkStatus prints only what is wrong with the rows' resources, and exits
// as plan does: exitChanges for something found, and an error for not having
// been able to look. installed is every guest that may be on their networks.
func (e env) checkStatus(ctx context.Context, project string, rows []statusRow, installed []host.Existing) (int, error) {
	wrong := []statusRow{}
	unchecked := unreadOf(rows, unreadTrouble)
	for _, row := range rows {
		said, known := e.wrong(ctx, row, installed)
		if !known {
			unchecked = append(unchecked, row.label())
		}
		if len(said) > 0 {
			row.Notes = said
			wrong = append(wrong, row)
		}
	}
	if e.json {
		err := writeJSON(e.stdout, struct {
			Project   string      `json:"project,omitempty"`
			Resources []statusRow `json:"resources"`
			Unchecked []string    `json:"unchecked"`
		}{project, wrong, append([]string{}, unchecked...)})
		if err != nil {
			return exitError, err
		}
	} else {
		for _, row := range wrong {
			for _, n := range row.Notes {
				fmt.Fprintln(e.stdout, n)
			}
		}
	}
	var err error
	if len(unchecked) > 0 {
		msg := "could not check all of: " + strings.Join(unchecked, ", ")
		if e.root {
			err = hint.New(msg, "see that systemctl show works")
		} else {
			err = hint.New(msg, "run it with sudo: whether a VM is in trouble is for root to read")
		}
	}
	switch {
	case len(wrong) == 0 && err != nil:
		return exitError, err
	case len(wrong) == 0:
		return exitOK, nil
	case err != nil:
		e.fail(err)
	}
	return exitChanges, nil
}

// wrong is what is wrong with a row's resource, or nothing, and whether
// systemd said enough to tell.
func (e env) wrong(ctx context.Context, row statusRow, installed []host.Existing) (said []string, known bool) {
	id, x := row.label(), row.unit
	if x.UnitPath == "" {
		return []string{id + " has not been made on this host; make it with: spawnah up"}, true
	}
	d := e.systemd.Detail(ctx, x.UnitName())
	was, _ := recordedGuest(x)
	// max_uptime ends a run as a timeout, which is no failure.
	maxed := d.result == "timeout" && was.MaxUptime > 0
	why := "; see why with: journalctl -e -u " + x.UnitName()
	switch {
	case d.active == "":
		return nil, false
	// Before what it is in trouble for, which says that it is tried again.
	case d.stranded():
		cause, start := ", most often because its network was not up", "spawnah start "+id
		if x.Kind == resource.KindNetwork {
			cause, start = "", "systemctl start "+x.UnitName()
		}
		return []string{fmt.Sprintf("%s is down: its restart could not be carried out%s; it is not tried again, so start it with: %s", id, cause, start)}, true
	case d.active != "inactive" && row.bad:
		return row.Notes, true
	case d.active == "failed":
		return []string{id + " is not up" + why}, true
	// Between runs is an ephemeral VM's way of life, unless the last one
	// failed.
	case d.waits() && d.result != "success" && !maxed:
		return []string{fmt.Sprintf("%s failed (%s) and is waiting to be started again%s", id, d.result, why)}, true
	// A container's restarts slow down, however well it ends each time: its
	// waits are over ten seconds after the fifth.
	case d.waits() && x.Kind == resource.KindContainer && d.restarts >= 5:
		return []string{fmt.Sprintf("%s keeps ending (%d restarts since it was last started) and is held back before it is started again%s", id, d.restarts, why)}, true
	case d.neverUp() && x.Kind != resource.KindNetwork:
		return []string{fmt.Sprintf("%s keeps failing to start (%d restarts since it was last started)%s", id, d.restarts, why)}, true
	case d.active == "active":
		if unit := e.leaseless(ctx, x); unit != "" {
			return []string{fmt.Sprintf("%s has no address from its DHCP server; see why with: journalctl -e -u %s", id, unit)}, true
		}
		return nil, true
	case d.active != "inactive" || d.queued:
		return nil, true
	case x.Kind == resource.KindNetwork:
		if on := e.inNeed(ctx, x, installed); len(on) > 0 {
			return []string{fmt.Sprintf("%s is down, and needed by %s%s", id, strings.Join(on, ", "), why)}, true
		}
		return nil, true
	case !e.meantUp(ctx, x):
		return nil, true
	case number(d.lastStart) == 0:
		return []string{id + " should start at boot, and has not been started since this host did" + why}, true
	// A container that ends well with a restart that lets it has finished, as
	// has a VM with never. systemctl stop leaves another order of times, but
	// not between a VM's end and its next start: one that was to be started
	// again, always or for having failed, is down because someone stopped it.
	case x.Kind == resource.KindVM && was.Restart == "" && !was.Ephemeral && d.result == "success" && d.endedItself:
		return []string{fmt.Sprintf("%s has powered itself off, and should be up; start it with: spawnah start %s, or have it stay down with: spawnah stop %s", id, id, id)}, true
	}
	return nil, true
}

// meantUp reports whether a VM or container is to be up unasked, as one that
// starts at boot is. stop and down turn that off, stop --until-boot does for
// now, and autostart = false never has it on.
func (e env) meantUp(ctx context.Context, x host.Existing) bool {
	was, _ := recordedGuest(x)
	return !was.Manual && !e.systemd.Disabled(ctx, x.UnitName()) && !e.stoppedUntilBoot(ctx, x)
}

// inNeed names the VMs and containers on a network that are meant to be up, or
// are up all the same.
func (e env) inNeed(ctx context.Context, network host.Existing, installed []host.Existing) []string {
	var on []string
	for _, x := range installed {
		was, ok := recordedGuest(x)
		if !ok || x.Project != network.Project ||
			was.Network != network.Name && !slices.ContainsFunc(was.NICs, func(n resource.NIC) bool { return n.Network == network.Name }) {
			continue
		}
		st := e.systemd.State(ctx, x.UnitName())
		if st == "active" || st == "activating" || e.meantUp(ctx, x) {
			on = append(on, x.ID())
		}
	}
	return on
}

// leaseless is the unit that asks for a running container's address, when it
// is to have one from a DHCP server and has none.
func (e env) leaseless(ctx context.Context, x host.Existing) string {
	var c resource.Container
	if x.Kind != resource.KindContainer || json.Unmarshal([]byte(x.Spec), &c) != nil || !c.HostLink.DHCP() {
		return ""
	}
	if _, none := e.dhcpAddress(ctx, c); !none {
		return ""
	}
	return ctnet.DHCPUnit(c.Netns())
}
