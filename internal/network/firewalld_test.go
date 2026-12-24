// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBindZone(t *testing.T) {
	cmd, bound, files, own, settle := firewalldCmd, firewalldBound, zoneFiles, zoneOwn, zoneSettle
	t.Cleanup(func() { firewalldCmd, firewalldBound, zoneFiles, zoneOwn, zoneSettle = cmd, bound, files, own, settle })
	zoneSettle = 0
	dir := t.TempDir()
	zoneFiles = []string{filepath.Join(dir, "usr.xml"), filepath.Join(dir, "etc.xml")}
	zoneOwn = zoneFiles[1]

	running, known, in := true, true, map[string]string{}
	zoneKnown, otherReload := false, false
	var calls []string
	firewalldBound = func(bridge string) (bool, bool, bool) { return running, in[bridge] != "", known }
	firewalldCmd = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[0] == "--reload":
			_, err := os.Stat(zoneOwn)
			zoneKnown = err == nil
			return "success", nil
		case strings.HasPrefix(args[0], "--get-zone-of-interface="):
			return in[strings.TrimPrefix(args[0], "--get-zone-of-interface=")], nil
		case !zoneKnown:
			// Another network's reload lands while this one waits.
			zoneKnown = otherReload
			return "Error: INVALID_ZONE: spawnah", errors.New("exit status 112")
		case strings.HasPrefix(args[1], "--change-interface="):
			in[strings.TrimPrefix(args[1], "--change-interface=")] = "spawnah"
		case strings.HasPrefix(args[1], "--remove-interface="):
			delete(in, strings.TrimPrefix(args[1], "--remove-interface="))
		}
		return "success", nil
	}

	// The first time, the zone is written and firewalld told to read it.
	reloaded := false
	if err := bindZone("sp-a", &reloaded); err != nil || in["sp-a"] != "spawnah" || !slices.Contains(calls, "--reload") {
		t.Fatalf("%v %v", err, calls)
	}
	if got, err := os.ReadFile(zoneOwn); err != nil || !strings.Contains(string(got), `<reject/>`) {
		t.Errorf("zone file: %v %s", err, got)
	}
	// Bound, or without firewalld, nothing is asked.
	calls = nil
	if err := bindZone("sp-a", &reloaded); err != nil || len(calls) != 0 {
		t.Errorf("asked again: %v %v", err, calls)
	}
	running = false
	if err := bindZone("sp-b", &reloaded); err != nil || len(calls) != 0 {
		t.Errorf("without firewalld: %v", calls)
	}
	running = true

	// A zone another network wrote, and is having read, is waited for.
	zoneKnown, calls = false, nil
	otherReload = true
	if err := bindZone("sp-f", new(bool)); err != nil || in["sp-f"] != "spawnah" || slices.Contains(calls, "--reload") {
		t.Errorf("written by another: %v %v", err, calls)
	}
	otherReload = false

	// firewalld is reloaded once at most, however often the zone is unknown.
	zoneKnown, calls = false, nil
	for range 3 {
		_ = bindZone("sp-c", &reloaded)
	}
	if slices.Contains(calls, "--reload") {
		t.Errorf("reloaded again: %v", calls)
	}
	zoneKnown = true

	// Where the binding cannot be seen, it is made once.
	known = false
	if err := bindZone("sp-d", &reloaded); !errors.Is(err, errUnknownLayout) || in["sp-d"] != "spawnah" {
		t.Errorf("unknown layout: %v", err)
	}
	known = true

	// Only spawnah's zone is taken away; an admin's stays.
	in["sp-e"] = "trusted"
	calls = nil
	if err := unbindZone("sp-e"); err != nil || in["sp-e"] != "trusted" || slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "remove") }) {
		t.Errorf("admin's: %v %v", err, calls)
	}
	if err := unbindZone("sp-a"); err != nil || in["sp-a"] != "" {
		t.Errorf("unbind: %v %v", err, in)
	}
}

// The zone's name is how firewalld and spawnah find it; its text names no tool.
func TestZoneText(t *testing.T) {
	zone := string(ZoneXML)
	if strings.Contains(zone, "spawnah") {
		t.Errorf("the zone names the tool:\n%s", zone)
	}
	for _, want := range []string{"<short>Guest bridges</short>", "<description>The bridges of nat and routed guest networks", `<zone target="ACCEPT">`} {
		if !strings.Contains(zone, want) {
			t.Errorf("no %q in\n%s", want, zone)
		}
	}
}
