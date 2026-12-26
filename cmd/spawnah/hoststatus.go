// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// cmdHostStatus reports what spawnah has installed, when there is no spec in
// the current directory. The unit files are the durable inventory: each one
// records its project, identity and realised spec.
func cmdHostStatus(ctx context.Context, e env, runningOnly bool) (int, error) {
	xs, err := host.DiscoverAll(e.unitDir)
	if err != nil {
		return exitError, err
	}
	e.running = runningOnly
	rows := e.installedRows(ctx, xs)
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Project != rows[j].Project {
			return rows[i].Project < rows[j].Project
		}
		return rows[i].ID < rows[j].ID
	})
	if e.check {
		return e.checkStatus(ctx, "", rows, xs)
	}
	if e.json {
		return exitOK, writeJSON(e.stdout, struct {
			Resources []statusRow `json:"resources"`
		}{rows})
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "PROJECT\tRESOURCE\tSTATE\tRESTARTS\tADDRESS")
	var notes []string
	for _, row := range rows {
		restarts, address := "-", statusAddress(row)
		if row.Restarts != nil {
			restarts = strconv.Itoa(*row.Restarts)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", row.Project, row.ID, row.State, restarts, address)
		notes = append(notes, row.Notes...)
	}
	if err := w.Flush(); err != nil {
		return exitError, err
	}
	for i, note := range notes {
		if i == 0 {
			fmt.Fprintln(e.stdout)
		}
		fmt.Fprintln(e.stdout, note)
	}
	e.noteUnread(rows)
	return exitOK, nil
}

// installedRows is what status shows of installed resources, from their units
// alone.
func (e env) installedRows(ctx context.Context, xs []host.Existing) []statusRow {
	switches := switchesOf(xs)
	rows := make([]statusRow, 0, len(xs))
	for _, x := range xs {
		state := e.systemd.State(ctx, x.UnitName())
		if e.running && (state != "active" || x.Kind == resource.KindNetwork) {
			continue
		}
		row := statusRow{Project: x.Project, ID: x.ID(), Kind: kindWord(x.ID()), Name: x.Name, State: state}
		e.fillInstalled(ctx, &row, x, switches)
		rows = append(rows, row)
	}
	return rows
}

// fillInstalled fills in what a row says of an installed resource besides its
// state, the same for the whole host as for one spec. It goes by the unit,
// which is what the resource runs as: a spec may have been edited since.
func (e env) fillInstalled(ctx context.Context, row *statusRow, x host.Existing, switches map[string]bool) {
	n, failed := e.systemd.Health(ctx, x.UnitName())
	if n >= 0 {
		row.Restarts = &n
	}
	e.fillAddress(ctx, row, x, switches)
	e.unitNotes(row, x, failed)
}

// switchesOf is which of the networks among xs are switches, by switchKey.
func switchesOf(xs []host.Existing) map[string]bool {
	switches := map[string]bool{}
	for _, x := range xs {
		var n resource.Network
		if x.Kind == resource.KindNetwork && json.Unmarshal([]byte(x.Spec), &n) == nil {
			switches[switchKey(x.Project, x.Name)] = n.Mode == config.ModeSwitch
		}
	}
	return switches
}

func switchKey(project, network string) string { return project + "\x00" + network }

func statusAddress(row statusRow) string {
	switch {
	case row.Subnet != "":
		return row.Subnet
	case row.Bridge != "":
		return "switch " + row.Bridge
	case row.Address != "":
		return row.Address
	case row.awaited:
		return "no lease yet"
	case row.MAC != "":
		return "mac " + row.MAC
	default:
		return "-"
	}
}

// fillAddress fills in a network's subnet and bridge, or a guest's address and
// MAC, from the spec x records.
func (e env) fillAddress(ctx context.Context, row *statusRow, x host.Existing, switches map[string]bool) {
	var cards []resource.NIC
	switch x.Kind {
	case resource.KindNetwork:
		var n resource.Network
		if json.Unmarshal([]byte(x.Spec), &n) == nil {
			row.Bridge = n.Bridge
			if n.Subnet.IsValid() {
				row.Subnet = n.Subnet.String()
			}
		}
	case resource.KindContainer:
		var c resource.Container
		if json.Unmarshal([]byte(x.Spec), &c) != nil {
			return
		}
		switch {
		case len(c.NICs) > 0 || c.HostLink == nil:
		case c.HostLink.DHCP():
			row.MAC = c.HostLink.MAC
			if row.State == "active" {
				row.Address, row.awaited = e.dhcpAddress(ctx, c)
			}
		default:
			row.Address, _, _ = strings.Cut(c.HostLink.Address, "/")
		}
		cards = c.NICs
	case resource.KindVM:
		var vm resource.VM
		if json.Unmarshal([]byte(x.Spec), &vm) != nil {
			return
		}
		if vm.Network != "" || vm.HostBridge != "" {
			cards = append(cards, resource.NIC{Network: vm.Network, HostBridge: vm.HostBridge, MAC: vm.MAC})
		}
		cards = append(cards, vm.NICs...)
	}
	if len(cards) == 0 {
		return
	}
	// The first card on a network of the spec's that gives out addresses is
	// the one with an address spawnah knows; a switch gives none to wait for.
	// With none it is the first on any of them, and then the first of all.
	leases := func(c resource.NIC) bool { return c.Network != "" && !switches[switchKey(x.Project, c.Network)] }
	i := slices.IndexFunc(cards, leases)
	if i < 0 {
		i = max(0, slices.IndexFunc(cards, func(c resource.NIC) bool { return c.Network != "" }))
	}
	row.MAC = cards[i].MAC
	if row.State == "active" && leases(cards[i]) {
		row.awaited = e.leasedAddress(row, x.Project, cards[i].Network, cards[i].MAC)
	}
}

// dhcpAddress is the address a running container's networkd holds, and whether
// it has none.
func (e env) dhcpAddress(ctx context.Context, c resource.Container) (address string, none bool) {
	lease := e.lease
	if lease == nil {
		lease = ctnet.LeaseOf
	}
	l, err := lease(ctx, c.Netns(), c.HostInterface())
	if err != nil || !l.Address.IsValid() {
		return "", true
	}
	return l.Address.Addr().String(), false
}
