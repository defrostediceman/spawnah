// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A container's init is ready to be stopped once it blocks or handles
// SIGTERM, and not before.
func TestCtReady(t *testing.T) {
	proc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proc, "42"), 0o755); err != nil {
		t.Fatal(err)
	}
	status := func(blk, cgt string) {
		t.Helper()
		content := "Name:\tsd-stubinit\nSigPnd:\t0000000000000000\nSigBlk:\t" + blk + "\nSigIgn:\t0000000000000000\nSigCgt:\t" + cgt + "\n"
		if err := os.WriteFile(filepath.Join(proc, "42", "status"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		blk, cgt string
		want     bool
	}{
		{"0000000000000000", "0000000000000000", false},
		{"fffc3f0e7ffafefd", "0000000000000000", true}, // nspawn's stub init, ready
		{"0000000000000000", "0000000000004000", true},
		{"0000000000000002", "0000000000000000", false}, // SIGINT only
	} {
		status(c.blk, c.cgt)
		if got := blocksTerm(proc, 42); got != c.want {
			t.Errorf("SigBlk %s SigCgt %s: %v", c.blk, c.cgt, got)
		}
	}
	if blocksTerm(proc, 43) {
		t.Error("no such process")
	}

	f := newFixture(t)
	f.env.proc = proc
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "machinectl" && strings.Join(args, " ") == "show lab-web --property=Leader --value" {
			return []byte("42\n"), nil
		}
		return nil, os.ErrNotExist
	}
	// Made ready a moment after it is asked.
	status("0000000000000000", "0000000000000000")
	time.AfterFunc(100*time.Millisecond, func() { status("fffc3f0e7ffafefd", "0000000000000000") })
	start := time.Now()
	if code := cmdInternal(f.env, []string{"ct-ready", "--project", "lab", "--name", "web"}); code != exitOK || time.Since(start) > 5*time.Second || f.out.Len() != 0 {
		t.Errorf("ready: code %d, took %s\n%s", code, time.Since(start), f.out)
	}
	// Never ready: it says so, and the start goes on.
	status("0000000000000000", "0000000000000000")
	if code := cmdInternal(f.env, []string{"ct-ready", "--project", "lab", "--name", "web", "--timeout", "200ms"}); code != exitOK || !strings.Contains(f.out.String(), "not ready to be stopped") {
		t.Errorf("never ready: code %d\n%s", code, f.out)
	}
}
