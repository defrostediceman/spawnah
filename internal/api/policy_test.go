// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"math"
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
		{Capture{MaxSeconds: 86400, MaxBytes: math.MaxInt64, AtOnce: 16}, true},
		{Capture{MaxSeconds: 0, MaxBytes: 24}, false},
		{Capture{MaxSeconds: -1, MaxBytes: 24}, false},
		{Capture{MaxSeconds: 86401, MaxBytes: 24}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 0}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 23}, false},
		{Capture{MaxSeconds: 1, MaxBytes: math.MaxInt64 + 1}, false},
		{Capture{MaxSeconds: 1, MaxBytes: 24, AtOnce: 17}, false},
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
