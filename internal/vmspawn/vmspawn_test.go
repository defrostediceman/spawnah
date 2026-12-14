// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmspawn

import (
	"context"
	"errors"
	"testing"

	"github.com/defrostediceman/spawnah/internal/hint"
)

func TestVersion(t *testing.T) {
	run := func(out string, err error) func(context.Context, string, ...string) ([]byte, error) {
		return func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "systemd-vmspawn" || len(args) != 1 || args[0] != "--version" {
				t.Errorf("ran %s %v", name, args)
			}
			return []byte(out), err
		}
	}
	if v, err := Version(context.Background(), run("systemd 262 (262.1-1.fc45)\n+PAM +AUDIT\n", nil)); err != nil || v != 262 {
		t.Errorf("%d %v", v, err)
	}
	for _, r := range []func(context.Context, string, ...string) ([]byte, error){run("whatever\n", nil), run("", errors.New("no"))} {
		if v, err := Version(context.Background(), r); err == nil {
			t.Errorf("%d, no error", v)
		}
	}
}

func TestCheck(t *testing.T) {
	for _, v := range []int{262, 263} {
		if err := Check(v); err != nil {
			t.Errorf("%d: %v", v, err)
		}
	}
	err := Check(259)
	if err == nil || err.Error() != "this host's systemd-vmspawn is systemd 259, and spawnah needs 262 or later" ||
		hint.Of(err) != "upgrade systemd, or the host: Fedora 45 has systemd 262" {
		t.Errorf("%v / %s", err, hint.Of(err))
	}
}
