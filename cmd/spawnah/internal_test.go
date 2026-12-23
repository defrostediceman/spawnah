// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

// vm-run knows its VM by its console socket's machine name, PROJECT-NAME.
func TestVMOfSocket(t *testing.T) {
	for socket, want := range map[string][2]string{
		"/run/spawnah/lab-web/console":   {"lab", "web"},
		"/run/spawnah/lab-my-vm/console": {"lab", "my-vm"},
		"/run/spawnah/lab/console":       {},
		"/run/spawnah/-web/console":      {},
		"/tmp/x/lab-web/console":         {},
		"/run/spawnah/lab-web/other":     {},
	} {
		project, name, ok := vmOfSocket(socket)
		if ok != (want != [2]string{}) || project != want[0] && ok || name != want[1] && ok {
			t.Errorf("%s: %q %q %v", socket, project, name, ok)
		}
	}
}
