// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package vmspawn says whether this host's systemd-vmspawn is one spawnah
// runs VMs with.
package vmspawn

import (
	"context"
	"fmt"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
)

// Min is the oldest systemd release whose vmspawn spawnah runs VMs with.
const Min = 262

// Version is the release of this host's systemd-vmspawn.
func Version(ctx context.Context, run func(ctx context.Context, name string, args ...string) ([]byte, error)) (int, error) {
	out, err := run(ctx, "systemd-vmspawn", "--version")
	if err != nil {
		return 0, err
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return Parse(first)
}

// Parse reads the first line of --version.
func Parse(line string) (int, error) {
	var v int
	if _, err := fmt.Sscanf(line, "systemd %d", &v); err != nil || v <= 0 {
		return 0, fmt.Errorf("systemd-vmspawn --version says %q, not a systemd release", line)
	}
	return v, nil
}

// Check is an error, with a hint, unless the release is Min or later.
func Check(version int) error {
	if version >= Min {
		return nil
	}
	return hint.New(fmt.Sprintf("this host's systemd-vmspawn is systemd %d, and spawnah needs %d or later", version, Min),
		"upgrade systemd, or the host: Fedora 45 has systemd %d", Min)
}
