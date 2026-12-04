// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package hint

import (
	"errors"
	"fmt"
	"testing"
)

func TestHints(t *testing.T) {
	base := errors.New("exit status 125")
	inner := Wrap(base, "check the image name: %s", "os:1")
	outer := fmt.Errorf("vm.web: %w", inner)

	if got := outer.Error(); got != "vm.web: exit status 125" {
		t.Errorf("message = %q; the hint must not be part of it", got)
	}
	if got := Of(outer); got != "check the image name: os:1" {
		t.Errorf("hint = %q", got)
	}
	if !errors.Is(outer, base) {
		t.Error("the cause is no longer reachable")
	}
	// The hint nearest the cause is the specific one.
	if got := Of(Wrap(outer, "general advice")); got != "check the image name: os:1" {
		t.Errorf("hint = %q", got)
	}
	if Of(base) != "" || Of(nil) != "" {
		t.Error("an error without a hint reported one")
	}
	if Wrap(nil, "x") != nil {
		t.Error("Wrap(nil) is not nil")
	}
	if got := Of(New("no console", "start it")); got != "start it" {
		t.Errorf("New: hint = %q", got)
	}
}
