// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// What a row's Unread can hold.
const (
	unreadAddress = "address"
	unreadTrouble = "trouble"
)

// label names a row's resource where rows can be of several projects.
func (r statusRow) label() string {
	if r.Project == "" {
		return r.ID
	}
	return r.Project + "/" + r.ID
}

// unitNotes fills in what status says under the table of an installed
// resource: x as its unit records it, and failed what systemd remembers of its
// credential commands.
func (e env) unitNotes(row *statusRow, x host.Existing, failed []credFailure) {
	row.unit = x
	id, st := row.label(), row.State
	was, _ := recordedGuest(x)
	commands := slices.Sorted(maps.Keys(was.CredentialCommands))
	var said []string
	// systemd keeps the outcome of a command's last run only, so a
	// failure here is why the VM is not up now.
	for _, f := range failed {
		if f.index < 0 {
			said = append(said, fmt.Sprintf("%s: %s; see which with: journalctl -e -u %s", id, f.how, x.UnitName()))
			continue
		}
		name := "(unknown)"
		if x.Kind == resource.KindVM && f.index < len(commands) {
			name = commands[f.index]
		}
		said = append(said, fmt.Sprintf("%s: the command for credential %s failed (%s) at %s; see why with: journalctl -e -u %s",
			id, name, f.how, f.when, x.UnitName()))
	}
	// A VM held to its guest's report is in trouble while it runs too, for as
	// long as the guest has not said it is well.
	if x.Kind == resource.KindVM && (len(commands) > 0 || was.HealthyStatus != "") && st != "inactive" && (st != "active" || was.HealthyStatus != "") {
		path := filepath.Join(e.dataRoot, resource.TroubleFile(x.Project, x.Name))
		t, ok := readTrouble(path)
		switch {
		case !ok && unreadable(path):
			row.Unread = append(row.Unread, unreadTrouble)
		case ok && !t.Since.IsZero() && (st == "active" || time.Since(t.Last) < staleTrouble):
			again := "it is tried again, more slowly the longer this lasts"
			if was.Restart == "never" && st != "active" {
				again = "with restart = \"never\" it is not tried again until spawnah up or systemctl start"
			}
			said = []string{fmt.Sprintf("%s has been in trouble since %s (%s); %s",
				id, t.Since.Local().Format("2006-01-02 15:04:05"), t.Error, again)}
		}
	}
	row.bad = len(said) > 0 || st == "failed"
	// systemd forgets its outcomes when it reloads its units, which
	// any `up` makes it do.
	switch {
	case len(said) > 0:
	case st == "failed":
		said = []string{fmt.Sprintf("%s is not up; see why with: journalctl -e -u %s", id, x.UnitName())}
	case st == "activating":
		said = []string{fmt.Sprintf("%s is starting, or between a stop and its next start; if it stays so, see why with: journalctl -e -u %s", id, x.UnitName())}
	}
	row.Notes = said
}

// unreadable reports whether there may be a file at path that this user, most
// often for not being root, cannot read.
func unreadable(path string) bool {
	f, err := os.Open(path) //nolint:gosec // a path under spawnah's own directory
	if err == nil {
		_ = f.Close()
		return false
	}
	return !errors.Is(err, fs.ErrNotExist)
}

// noteUnread says what the rows leave out for not being this user's to read.
func (e env) noteUnread(rows []statusRow) {
	sudo := "; run it with sudo to see"
	if e.root {
		sudo = ""
	}
	if ids := unreadOf(rows, unreadAddress); len(ids) > 0 {
		fmt.Fprintf(e.stderr, "note: whether these have an address could not be read%s: %s\n", sudo, strings.Join(ids, ", "))
	}
	if ids := unreadOf(rows, unreadTrouble); len(ids) > 0 {
		fmt.Fprintf(e.stderr, "note: whether these are in trouble could not be read%s: %s\n", sudo, strings.Join(ids, ", "))
	}
}

func unreadOf(rows []statusRow, what string) []string {
	var ids []string
	for _, r := range rows {
		if slices.Contains(r.Unread, what) {
			ids = append(ids, r.label())
		}
	}
	return ids
}
