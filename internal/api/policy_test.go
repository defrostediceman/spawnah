// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapturePolicy(t *testing.T) {
	uid := uint32(1000)
	for _, c := range []struct {
		capture Capture
		ok      bool
	}{
		{Capture{}, true},
		{Capture{MaxSeconds: 1, MaxBytes: 24}, true},
		{Capture{MaxSeconds: 86400, MaxBytes: math.MaxInt64, AtOnce: 8}, true},
		{Capture{MaxSeconds: 0, MaxBytes: 24}, false},
		{Capture{MaxSeconds: -1, MaxBytes: 24}, false},
		{Capture{MaxSeconds: 86401, MaxBytes: 24}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 0}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 23}, false},
		{Capture{MaxSeconds: 1, MaxBytes: math.MaxInt64 + 1}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 24, AtOnce: 9}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 24, AtOnce: -1}, false},
		{Capture{AtOnce: 1}, false},
	} {
		p := Policy{UID: &uid, ProjectPrefix: "lb", Images: []string{"quay.io/fedora/"},
			Ceilings: Ceilings{VMs: 1, CPUs: 1, Memory: 1, Disk: 1}, Capture: c.capture}
		if err := p.validate(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.capture, err)
		}
	}
}

// An empty [capture] is a mistake, not a client that may capture nothing.
func TestEmptyCapturePolicy(t *testing.T) {
	const base = "uid = 1000\nproject_prefix = \"lb\"\nimages = [\"quay.io/fedora/\"]\n[ceilings]\nvms = 1\ncpus = 1\nmemory = \"1G\"\ndisk = \"1G\"\n"
	for _, c := range []struct {
		capture string
		ok      bool
	}{{"", true}, {"[capture]\n", false}, {"[capture]\nmax_seconds = 0\n", false}, {"[capture]\nmax_seconds = 1\nmax_bytes = \"1M\"\n", true}} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "lab.toml"), []byte(base+c.capture), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadPolicies(dir, uint32(os.Getuid()))
		if (err == nil) != c.ok || (err != nil && !strings.Contains(err.Error(), "max_seconds")) {
			t.Errorf("%q: %v", c.capture, err)
		}
	}
}
