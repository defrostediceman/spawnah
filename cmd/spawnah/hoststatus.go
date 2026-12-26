// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// cmdHostStatus reports what spawnah has installed, when there is no spec in
// the current directory. The unit files are the durable inventory: each one
// records its project, identity and realised spec.
func cmdHostStatus(ctx context.Context, e env, runningOnly bool) error {
	xs, err := host.DiscoverAll(e.unitDir)
	if err != nil {
		return err
	}
	e.running = runningOnly
	rows := e.installedRows(ctx, xs)
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Project != rows[j].Project {
			return rows[i].Project < rows[j].Project
		}
		return rows[i].ID < rows[j].ID
	})
	if e.json {
		return writeJSON(e.stdout, struct {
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
		return err
	}
	for i, note := range notes {
		if i == 0 {
			fmt.Fprintln(e.stdout)
		}
		fmt.Fprintln(e.stdout, note)
	}
	return nil
}

// installedRows is what status shows of installed resources, from their units
// alone.
func (e env) installedRows(ctx context.Context, xs []host.Existing) []statusRow {
	switches := map[string]bool{}
	for _, x := range xs {
		var n resource.Network
		if x.Kind == resource.KindNetwork && json.Unmarshal([]byte(x.Spec), &n) == nil {
			switches[x.Project+"\x00"+x.Name] = n.Mode == "switch"
		}
	}
	rows := make([]statusRow, 0, len(xs))
	for _, x := range xs {
		state := e.systemd.State(ctx, x.UnitName())
		if e.running && (state != "active" || x.Kind == resource.KindNetwork) {
			continue
		}
		row := statusRow{Project: x.Project, ID: x.ID(), Kind: kindWord(x.ID()), Name: x.Name, State: state}
		n, _ := e.systemd.Health(ctx, x.UnitName())
		if n >= 0 {
			row.Restarts = &n
		}
		installedAddress(e, x, state, switches, &row)
		switch state {
		case "failed":
			row.Notes = []string{fmt.Sprintf("%s/%s is not up; see why with: journalctl -e -u %s", x.Project, x.ID(), x.UnitName())}
		case "activating":
			row.Notes = []string{fmt.Sprintf("%s/%s is still starting; if it stays so, see why with: journalctl -e -u %s", x.Project, x.ID(), x.UnitName())}
		}
		rows = append(rows, row)
	}
	return rows
}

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

func installedAddress(e env, x host.Existing, state string, switches map[string]bool, row *statusRow) {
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
		if len(c.NICs) == 0 && c.HostLink != nil {
			row.Address, _, _ = strings.Cut(c.HostLink.Address, "/")
			return
		}
		if len(c.NICs) > 0 {
			nic := c.NICs[0]
			for _, candidate := range c.NICs {
				if candidate.Network != "" && !switches[x.Project+"\x00"+candidate.Network] {
					nic = candidate
					break
				}
			}
			row.MAC = nic.MAC
			if state == "active" {
				if nic.Network != "" && !switches[x.Project+"\x00"+nic.Network] {
					row.Address = e.leasedAddress(x.Project, nic.Network, row.MAC)
					row.awaited = row.Address == ""
				}
			}
		}
	case resource.KindVM:
		var vm resource.VM
		if json.Unmarshal([]byte(x.Spec), &vm) != nil {
			return
		}
		network, mac := "", ""
		if vm.Network != "" && !switches[x.Project+"\x00"+vm.Network] {
			network, mac = vm.Network, vm.MAC
		}
		for _, nic := range vm.NICs {
			if network == "" && nic.Network != "" && !switches[x.Project+"\x00"+nic.Network] {
				network, mac = nic.Network, nic.MAC
			}
		}
		if mac == "" {
			network, mac = vm.Network, vm.MAC
			if network == "" && len(vm.NICs) > 0 {
				network, mac = vm.NICs[0].Network, vm.NICs[0].MAC
			}
		}
		row.MAC = mac
		if state == "active" && network != "" && !switches[x.Project+"\x00"+network] {
			row.Address = e.leasedAddress(x.Project, network, mac)
			row.awaited = row.Address == ""
		}
	}
}
