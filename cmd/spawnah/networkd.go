// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// leaveAlone has systemd-networkd keep off the links of the project's units.
// The units call it before they make one, so a failure is only said: a guest
// that starts without it is better than none.
func (e env) leaveAlone(ctx context.Context, project string) {
	if e.networkd.Dir == "" {
		return
	}
	err := e.networkd.LeaveAlone(ctx, project, func() ([]string, error) {
		existing, err := host.Discover(e.unitDir, project)
		return linksOf(existing), err
	})
	e.sayNetworkd(project, err)
}

func (e env) sayNetworkd(project string, err error) {
	if err != nil {
		fmt.Fprintf(e.stderr, "spawnah: systemd-networkd, if it runs, may take %s's guests off their networks: %v\n", project, err)
	}
}

// linksOf are a project's bridges and the host's ends of its guests' cards.
func linksOf(existing []host.Existing) []string {
	var links []string
	for _, x := range existing {
		if x.Kind == resource.KindNetwork {
			links = append(links, resource.BridgeName(x.Project, x.Name))
		}
		for _, c := range bridgeCards(x) {
			links = append(links, c.Tap)
		}
	}
	return links
}

// besideNetworkd is what a command that may have changed the project does
// last: guests that have gone are networkd's to manage again, and those that
// were started by a spawnah that did not see to it are put right.
func (e env) besideNetworkd(ctx context.Context, project string) {
	if e.networkd.Dir == "" {
		return
	}
	// Interrupted, the command has changed something all the same.
	ctx = context.WithoutCancel(ctx)
	e.leaveAlone(ctx, project)
	existing, err := host.Discover(e.unitDir, project)
	if err != nil {
		return // said already
	}
	e.sayNetworkd(project, e.networkd.LookAgain(ctx, linksOf(existing)))
	for _, x := range existing {
		e.repair(bridgeCards(x), func(format string, a ...any) { fmt.Fprintf(e.stderr, "note: "+x.ID()+": "+format+"\n", a...) })
	}
}

// bridgeCards are the host's ends of a VM's or a container's cards that are
// on bridges, as its unit records them.
func bridgeCards(x host.Existing) []network.Card {
	var out []network.Card
	for _, c := range cardsOf(x) {
		out = append(out, network.Card{Tap: c.Tap, Bridge: c.Bridge})
	}
	var ct resource.Container
	if x.Kind == resource.KindContainer && json.Unmarshal([]byte(x.Spec), &ct) == nil && ct.HostLink != nil && ct.HostLink.Tap != "" {
		out = append(out, network.Card{Tap: ct.HostLink.Tap, Bridge: ct.HostLink.Parent})
	}
	return out
}
