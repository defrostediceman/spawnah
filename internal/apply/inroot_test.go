// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInRoot(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"run/app", "srv/data"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// As Debian has it: an absolute link, which is the root's /run inside.
	if err := os.MkdirAll(filepath.Join(root, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"var/run": "/run", "data": "srv/data", "loop": "/loop"} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]bool{
		"/var/run/app": true, "/data": true, "/srv/data/../data": true, "/run/app": true,
		"/var/run/nope": false, "/nope": false, "/loop": false,
	} {
		if got := inRoot(root, path); got != want {
			t.Errorf("inRoot(%s) = %v; want %v", path, got, want)
		}
	}
}
