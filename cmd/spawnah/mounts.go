// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"
)

// internalMountsReady fails if a mount its unit wants is not there, so that a
// guest does not start on the empty directory under it and the unit's restart
// policy tries again. It waits a little first, or systemd would count a quick
// run of failures and give up.
func internalMountsReady(e env, fs *flag.FlagSet, args []string) error {
	name := fs.String("unit", "", "the unit that is starting")
	timeout := fs.Duration("timeout", 10*time.Second, "how long to wait")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--unit is required")
	}
	ctx := context.Background()
	for end := time.Now().Add(*timeout); ; {
		missing, err := e.missingMounts(ctx, *name)
		if err == nil && len(missing) == 0 {
			return nil
		}
		if !time.Now().Before(end) {
			if err != nil {
				return err
			}
			return fmt.Errorf("not mounted: %s; see why with: systemctl status '%s'", strings.Join(missing, ", "), strings.Join(missing, "' '"))
		}
		time.Sleep(min(500*time.Millisecond, *timeout))
	}
}

// shownName is a unit's name from a list systemctl shows: one with a backslash
// in it, as the mount of a path with a "-" has, is shown quoted and escaped.
func shownName(s string) string {
	if q, ok := strings.CutPrefix(s, `"`); ok {
		s = strings.ReplaceAll(strings.TrimSuffix(q, `"`), `\\`, `\`)
	}
	return s
}

// missingMounts is the mounts a unit wants that systemd knows and that are not
// active. One that systemd skipped, as its conditions are not met, is not
// missing: nothing is meant to be mounted there, as at /var/lib/machines.
func (e env) missingMounts(ctx context.Context, name string) ([]string, error) {
	out, err := e.run(ctx, "systemctl", "show", "-p", "Wants", "--value", "--", name)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, m := range strings.Fields(string(out)) {
		m = shownName(m)
		if !strings.HasSuffix(m, ".mount") {
			continue
		}
		out, err := e.run(ctx, "systemctl", "show", "-p", "LoadState", "-p", "ActiveState",
			"-p", "ConditionResult", "-p", "ConditionTimestampMonotonic", "--", m)
		if err != nil {
			return nil, err
		}
		got := map[string]string{}
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			k, v, _ := strings.Cut(l, "=")
			got[k] = v
		}
		// the result is also "no" before the conditions were ever looked at
		skipped := got["ConditionResult"] == "no" && got["ConditionTimestampMonotonic"] != "0"
		if got["LoadState"] == "loaded" && got["ActiveState"] != "active" && !skipped {
			missing = append(missing, m)
		}
	}
	return missing, nil
}
