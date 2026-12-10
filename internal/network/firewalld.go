// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
)

// FirewalldZone is the zone the bridge of a network with a way out is put in
// where firewalld runs: firewalld's rules see every forwarded packet after
// spawnah's, and reject what comes from an interface in no zone.
const FirewalldZone = "spawnah"

// ZoneXML is the zone's definition. Its target lets anything from the zone
// through, as libvirt's zone does: spawnah's own rules say what guests may do.
//
//go:embed spawnah-zone.xml
var ZoneXML []byte

// Where the zone is written when no package has installed it.
var (
	zoneFiles = []string{"/usr/lib/firewalld/zones/spawnah.xml", "/etc/firewalld/zones/spawnah.xml"}
	zoneOwn   = "/etc/firewalld/zones/spawnah.xml"
)

// firewalldCmd runs firewall-cmd; tests replace it.
var firewalldCmd = func(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "firewall-cmd", args...).CombinedOutput() //nolint:gosec // fixed options and a bridge name spawnah made
	return strings.TrimSpace(string(out)), err
}

// firewalldBound reports whether firewalld runs, and whether it has bridge in
// a zone, from its own nftables table: cheap enough to ask every second.
var firewalldBound = func(bridge string) (running, bound bool) {
	c, err := nftables.New()
	if err != nil {
		return false, false
	}
	t := &nftables.Table{Family: nftables.TableFamilyINet, Name: "firewalld"}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return false, false
	}
	for _, ch := range chains {
		if ch.Table.Name != t.Name {
			continue
		}
		running = true
		// firewalld 2 dispatches by interface here; 1, in the _ZONES chains.
		if ch.Name != "filter_FORWARD_dispatch" && ch.Name != "filter_FORWARD_ZONES" {
			continue
		}
		rules, err := c.GetRules(t, ch)
		if err != nil {
			continue
		}
		for _, r := range rules {
			for _, e := range r.Exprs {
				if cmp, ok := e.(*expr.Cmp); ok && string(bytesTrim(cmp.Data)) == bridge {
					return true, true
				}
			}
		}
	}
	return running, false
}

// bindZone puts bridge in spawnah's zone, for as long as firewalld runs, if
// firewalld has it in none. A zone an admin chose is left alone.
func bindZone(bridge string, logf func(string, ...any)) {
	running, bound := firewalldBound(bridge)
	if !running || bound {
		return
	}
	out, err := firewalldCmd("--zone="+FirewalldZone, "--change-interface="+bridge)
	if err != nil && strings.Contains(out, "INVALID_ZONE") {
		if err = installZone(); err == nil {
			out, err = firewalldCmd("--zone="+FirewalldZone, "--change-interface="+bridge)
		}
	}
	if err != nil {
		logf("putting %s in firewalld's zone %s: %v: %s", bridge, FirewalldZone, err, out)
		return
	}
	logf("%s is in firewalld's zone %s", bridge, FirewalldZone)
}

// installZone writes the zone where firewalld reads its own, and has it read
// them again. That forgets which interfaces were put in zones while it ran:
// each network puts its bridge back within a second.
func installZone() error {
	for _, f := range zoneFiles {
		if _, err := os.Stat(f); err == nil {
			_, err := firewalldCmd("--reload")
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(zoneOwn), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(zoneOwn, ZoneXML, 0o644); err != nil { //nolint:gosec // as firewalld's own zones are
		return err
	}
	if out, err := firewalldCmd("--reload"); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// unbindZone takes bridge out of spawnah's zone, if it is there.
func unbindZone(bridge string) error {
	if running, bound := firewalldBound(bridge); !running || !bound {
		return nil
	}
	out, err := firewalldCmd("--zone="+FirewalldZone, "--remove-interface="+bridge)
	if err != nil && !strings.Contains(out, "UNKNOWN_INTERFACE") && !strings.Contains(out, "ZONE_CONFLICT") {
		return errors.New(out)
	}
	return nil
}
