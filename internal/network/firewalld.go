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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "firewall-cmd", args...).CombinedOutput() //nolint:gosec // fixed options and a bridge name spawnah made
	return strings.TrimSpace(string(out)), err
}

// firewalldBound reports whether firewalld runs, and whether it has bridge in
// a zone, from its own nftables table: cheap enough to ask every second. known
// is false where the table is not laid out as firewalld 0.9 to 2 lay it out.
var firewalldBound = func(bridge string) (running, bound, known bool) {
	c, err := nftables.New()
	if err != nil {
		return false, false, false
	}
	t := &nftables.Table{Family: nftables.TableFamilyINet, Name: "firewalld"}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return false, false, false
	}
	for _, ch := range chains {
		if ch.Table.Name != t.Name {
			continue
		}
		running = true
		// Where each release dispatches forwarded packets by interface.
		switch ch.Name {
		case "filter_FORWARD_dispatch", "filter_FORWARD_ZONES", "filter_FORWARD_IN_ZONES":
		default:
			continue
		}
		known = true
		rules, err := c.GetRules(t, ch)
		if err != nil {
			continue
		}
		for _, r := range rules {
			for _, e := range r.Exprs {
				if cmp, ok := e.(*expr.Cmp); ok && string(bytesTrim(cmp.Data)) == bridge {
					return true, true, true
				}
			}
		}
	}
	return running, false, known
}

// keepZone puts bridge in spawnah's zone whenever firewalld has it in none,
// until done is closed. A zone an admin chose is left alone. Failures are
// tried again more and more slowly, and said once a minute.
func keepZone(done <-chan struct{}, bridge string, logf func(string, ...any)) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var (
		wait, waited time.Duration
		said         time.Time
		reloaded     bool
	)
	for {
		if waited >= wait {
			waited = 0
			err := bindZone(bridge, &reloaded)
			switch {
			case err == nil:
				wait = 0
			case errors.Is(err, errUnknownLayout):
				return
			default:
				wait = min(max(2*wait, 2*time.Second), time.Minute)
				if time.Since(said) >= time.Minute {
					logf("putting %s in firewalld's zone %s: %v", bridge, FirewalldZone, err)
					said = time.Now()
				}
			}
		}
		select {
		case <-done:
			return
		case <-tick.C:
			waited += time.Second
		}
	}
}

var errUnknownLayout = errors.New("firewalld's rules are not laid out as expected")

// bindZone puts bridge in spawnah's zone if firewalld has it in none. The
// zone is installed, and firewalld reloaded, once at most.
func bindZone(bridge string, reloaded *bool) error {
	running, bound, known := firewalldBound(bridge)
	if !running || bound {
		return nil
	}
	out, err := firewalldCmd("--zone="+FirewalldZone, "--change-interface="+bridge)
	if err != nil && strings.Contains(out, "INVALID_ZONE") && !*reloaded {
		*reloaded = true
		// Another network may have written it and be having it read.
		if zoneWritten() {
			time.Sleep(zoneSettle)
			out, err = firewalldCmd("--zone="+FirewalldZone, "--change-interface="+bridge)
		}
		if err != nil && strings.Contains(out, "INVALID_ZONE") {
			if err = installZone(); err == nil {
				out, err = firewalldCmd("--zone="+FirewalldZone, "--change-interface="+bridge)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	if !known {
		// Bound, but whether it stays so cannot be seen: once is all.
		return errUnknownLayout
	}
	return nil
}

// installZone writes the zone where firewalld reads its own, unless it is
// there, and has firewalld read them again. That forgets what was changed in
// firewalld without --permanent: each network puts its bridge back within a
// second.
func installZone() error {
	if !zoneWritten() {
		if err := os.MkdirAll(filepath.Dir(zoneOwn), 0o750); err != nil {
			return err
		}
		tmp := zoneOwn + ".spawnah-tmp"
		if err := os.WriteFile(tmp, ZoneXML, 0o644); err != nil { //nolint:gosec // as firewalld's own zones are
			return err
		}
		if err := os.Rename(tmp, zoneOwn); err != nil {
			return err
		}
	}
	if out, err := firewalldCmd("--reload"); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func zoneWritten() bool {
	for _, f := range zoneFiles {
		if _, err := os.Stat(f); err == nil {
			return true
		}
	}
	return false
}

// zoneSettle is how long a network waits for another's reload.
var zoneSettle = 2 * time.Second

// unbindZone takes bridge out of spawnah's zone, if it is in that zone.
func unbindZone(bridge string) error {
	if running, bound, _ := firewalldBound(bridge); !running || !bound {
		return nil
	}
	if zone, err := firewalldCmd("--get-zone-of-interface=" + bridge); err != nil || zone != FirewalldZone {
		return nil
	}
	out, err := firewalldCmd("--zone="+FirewalldZone, "--remove-interface="+bridge)
	if err != nil && !strings.Contains(out, "UNKNOWN_INTERFACE") && !strings.Contains(out, "INVALID_ZONE") {
		return fmt.Errorf("taking %s out of firewalld's zone %s: %w: %s", bridge, FirewalldZone, err, out)
	}
	return nil
}
