// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package ctnet

import "testing"

func TestParseLink(t *testing.T) {
	for _, s := range []string{"vt-1,02:00:00:00:00:01,sp-1", "vt-1,02:00:00:00:00:01,sp-1,10.0.0.5"} {
		l, err := ParseLink(s)
		if err != nil || l.String() != s {
			t.Errorf("%q: %+v, %v", s, l, err)
		}
	}
	for _, s := range []string{"", "vt-1,02:00:00:00:00:01", "vt-1,nomac,sp-1", "vt-1,02:00:00:00:00:01,sp-1,x", ",02:00:00:00:00:01,sp-1"} {
		if _, err := ParseLink(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
}
