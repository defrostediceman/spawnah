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

// A container's init is ready to be stopped once it has blocked all the
// signals, and not before.
func TestCtReady(t *testing.T) {
	proc := t.TempDir()
	for _, pid := range []string{"42", "7"} {
		if err := os.MkdirAll(filepath.Join(proc, pid), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	status := func(blk string) {
		t.Helper()
		content := "Name:\t(sd-stubinit)\nSigPnd:\t0000000000000000\nSigBlk:\t" + blk + "\nSigIgn:\t0000000000000000\nSigCgt:\t0000000000000000\n"
		if err := os.WriteFile(filepath.Join(proc, "42", "status"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		blk   string
		ready bool
	}{
		{"0000000000000000", false},
		{"fffc3f0e7ffafefd", true}, // nspawn's init, waiting
		// What nspawn itself blocks, SIGTERM among them, should its child
		// still have that.
		{"0000000200014002", false},
		{"0000000000004000", false},
	} {
		status(c.blk)
		if ready, gone := initReady(proc, 42); ready != c.ready || gone {
			t.Errorf("SigBlk %s: ready %v, gone %v", c.blk, ready, gone)
		}
	}
	if _, gone := initReady(proc, 43); !gone {
		t.Error("no such process")
	}

	f := newFixture(t)
	f.env.proc = proc
	f.env.root = true
	asked := 0
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "machinectl" && strings.Join(args, " ") == "show lab-web --property=Leader --value" {
			asked++
			return []byte("42\n"), nil
		}
		return nil, os.ErrNotExist
	}
	ready := func(extra ...string) (int, time.Duration) {
		f.out.Reset()
		start := time.Now()
		code := cmdInternal(f.env, append([]string{"ct-ready", "--project", "lab", "--name", "web", "--main-pid", "7"}, extra...))
		return code, time.Since(start)
	}
	// Made ready a moment after it is asked; machined is asked once.
	status("0000000000000000")
	time.AfterFunc(100*time.Millisecond, func() { status("fffc3f0e7ffafefd") })
	if code, took := ready(); code != exitOK || took > 5*time.Second || f.out.Len() != 0 || asked != 1 {
		t.Errorf("ready: code %d, took %s, asked %d\n%s", code, took, asked, f.out)
	}
	// Never ready: it says so, and the start goes on.
	status("0000000000000000")
	if code, _ := ready("--timeout", "200ms"); code != exitOK || !strings.Contains(f.out.String(), "not ready to be stopped") {
		t.Errorf("never ready: code %d\n%s", code, f.out)
	}
	// nspawn has gone, as when the program ends at once: no waiting.
	if err := os.Remove(filepath.Join(proc, "7")); err != nil {
		t.Fatal(err)
	}
	if code, took := ready(); code != exitOK || took > time.Second || f.out.Len() != 0 {
		t.Errorf("ended: code %d, took %s\n%s", code, took, f.out)
	}
}
