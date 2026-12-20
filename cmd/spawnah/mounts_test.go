// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"slices"
	"strings"
	"testing"
)

func TestMountsReady(t *testing.T) {
	for _, tc := range []struct {
		name, wants, shown string
		missing            string
	}{
		{"mounted", "network-online.target data.mount", "LoadState=loaded\nActiveState=active\n", ""},
		{"failed", "network-online.target data.mount", "LoadState=loaded\nActiveState=failed\n", "data.mount"},
		{"failed, with a dash in its path", `network-online.target "srv-my\\x2dshare.mount"`, "LoadState=loaded\nActiveState=failed\n", `srv-my\x2dshare.mount`},
		{"skipped by its conditions", "data.mount", "LoadState=loaded\nActiveState=inactive\nConditionResult=no\nConditionTimestampMonotonic=7\n", ""},
		{"not tried yet", "data.mount", "LoadState=loaded\nActiveState=inactive\nConditionResult=no\nConditionTimestampMonotonic=0\n", "data.mount"},
		{"failed, its conditions met", "data.mount", "LoadState=loaded\nActiveState=failed\nConditionResult=yes\nConditionTimestampMonotonic=7\n", "data.mount"},
		{"no such mount", "data.mount", "LoadState=not-found\nActiveState=inactive\n", ""},
		{"none wanted", "network-online.target", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := env{run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[len(args)-1] == "web.service" {
					return []byte(tc.wants + "\n"), nil
				}
				if got := args[len(args)-1]; got != "data.mount" && got != `srv-my\x2dshare.mount` {
					t.Errorf("asked about %q", got)
				}
				// as systemctl does, only what is asked for
				var shown strings.Builder
				for _, l := range strings.SplitAfter(tc.shown, "\n") {
					if k, _, _ := strings.Cut(l, "="); slices.Contains(args, k) {
						shown.WriteString(l)
					}
				}
				return []byte(shown.String()), nil
			}}
			err := internalMountsReady(e, flag.NewFlagSet("", flag.ContinueOnError), []string{"--unit", "web.service", "--timeout", "1ms"})
			if tc.missing == "" && err != nil {
				t.Errorf("err = %v, want none", err)
			}
			if tc.missing != "" && (err == nil || !strings.Contains(err.Error(), "not mounted: "+tc.missing+"; see why with: systemctl status '"+tc.missing+"'")) {
				t.Errorf("err = %v, want %s not mounted", err, tc.missing)
			}
		})
	}
}
