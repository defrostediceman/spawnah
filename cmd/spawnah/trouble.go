// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"time"
)

// trouble is kept about a VM between its starts, so that one that keeps
// failing is retried more slowly the longer it fails. systemd's own back-off
// will not do: it counts every restart, healthy ones included.
type trouble struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last"`
	Error string    `json:"error,omitempty"`
}

const (
	// settled is how long a VM has to stay up for its trouble to be over,
	// and how soon it has to stop to count as never having run.
	settled = 10 * time.Second
	// staleTrouble is how long after the last start trouble is forgotten. It
	// must exceed the longest wait plus the commands' time.
	staleTrouble = 10 * time.Minute
	// blindWait is the wait before every start when the note cannot be
	// kept, so that not knowing never means a try every few seconds.
	blindWait = 15 * time.Second
)

func troubleWait(lasted time.Duration) time.Duration {
	switch {
	case lasted < time.Minute:
		return 0
	case lasted < 5*time.Minute:
		return 15 * time.Second
	case lasted < 30*time.Minute:
		return time.Minute
	}
	return 5 * time.Minute
}

func (t *trouble) begin(now time.Time) time.Duration {
	// Nothing tried for a long while, or times that have not happened yet
	// because the clock was set back: what was noted is no guide.
	if now.Sub(t.Last) > staleTrouble || t.Last.After(now) || t.Since.After(now) {
		*t = trouble{}
	}
	t.Last = now
	if t.Since.IsZero() {
		return 0
	}
	return troubleWait(now.Sub(t.Since))
}

func (t *trouble) went(now time.Time, what string) {
	if t.Since.IsZero() || t.Since.After(now) {
		t.Since = now
	}
	// Noted as of now, not the start: a VM held to its guest's report may run
	// long before failing.
	t.Last = now
	t.Error = what
}

func (t *trouble) over() { t.Since, t.Error = time.Time{}, "" }

func readTrouble(path string) (trouble, bool) {
	var t trouble
	data, err := os.ReadFile(path) //nolint:gosec // the unit names the path
	if err != nil || json.Unmarshal(data, &t) != nil {
		return trouble{}, false
	}
	return t, true
}

func (t trouble) write(path string) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil { //nolint:gosec // the unit names the path
		return err
	}
	return os.Rename(tmp, path) //nolint:gosec // the unit names the path
}

func noteTrouble(e env, path string, change func(*trouble)) (trouble, bool) {
	t, _ := readTrouble(path)
	change(&t)
	if err := t.write(path); err != nil {
		_, _ = e.stderr.Write([]byte("spawnah: keeping the note of the VM's trouble: " + err.Error() + "\n"))
		return t, false
	}
	return t, true
}
