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
	cmd, bound, files, own := firewalldCmd, firewalldBound, zoneFiles, zoneOwn
	t.Cleanup(func() { firewalldCmd, firewalldBound, zoneFiles, zoneOwn = cmd, bound, files, own })
	dir := t.TempDir()
	zoneFiles = []string{filepath.Join(dir, "usr.xml"), filepath.Join(dir, "etc.xml")}
	zoneOwn = zoneFiles[1]

	running, in := true, map[string]bool{}
	zoneKnown := false
	var calls []string
	firewalldBound = func(bridge string) (bool, bool) { return running, in[bridge] }
	firewalldCmd = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[0] == "--reload":
			_, err := os.Stat(zoneOwn)
			zoneKnown = err == nil
			return "success", nil
		case !zoneKnown:
			return "Error: INVALID_ZONE: spawnah", errors.New("exit status 112")
		case strings.HasPrefix(args[1], "--change-interface="):
			in[strings.TrimPrefix(args[1], "--change-interface=")] = true
		}
		return "success", nil
	}
	var said []string
	logf := func(f string, a ...any) { said = append(said, f) }

	// The first time, the zone is written and firewalld told to read it.
	bindZone("sp-a", logf)
	if !in["sp-a"] || !slices.Contains(calls, "--reload") {
		t.Fatalf("calls %v", calls)
	}
	if got, err := os.ReadFile(zoneOwn); err != nil || !strings.Contains(string(got), `<zone target="ACCEPT">`) {
		t.Errorf("zone file: %v %s", err, got)
	}
	// Bound, or in a zone of the admin's, it is left; without firewalld,
	// nothing is asked.
	calls = nil
	bindZone("sp-a", logf)
	running = false
	bindZone("sp-b", logf)
	if len(calls) != 0 {
		t.Errorf("asked again: %v", calls)
	}
	running = true
	if err := unbindZone("sp-a"); err != nil || calls[0] != "--zone=spawnah --remove-interface=sp-a" {
		t.Errorf("unbind: %v %v", err, calls)
	}
	if err := unbindZone("sp-none"); err != nil || len(calls) != 1 {
		t.Errorf("unbind of one in no zone: %v %v", err, calls)
	}
}
