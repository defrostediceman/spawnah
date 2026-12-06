// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"time"
)

// A VM with a credential command is started again by systemd whenever it
// stops, and the command runs before every start. Left at that, a command
// that fails is run every few seconds for ever, and so is one that works
// for a VM that dies at once, which is worse: each run may make a token
// that can be used once. Nothing should give up either: a VM that nobody is
// watching has to come back by itself when what was wrong is put right.
//
// So trouble is slowed down. A VM is in trouble from when one of its
// commands fails, or it stops within moments of starting, until it has next
// stayed up for a while. That is noted, with when it began, and every start
// waits before any command runs, the longer the trouble has lasted. systemd's
// own back-off will not do: it counts every restart, and a VM that takes one
// job and powers off restarts all day in good health.
//
// Three of the VM's unit's commands keep the note: cred-wait, first, does
// the waiting; cred-run records a command that failed; vm-run records a VM
// that stopped too soon, and ends the trouble once one has stayed up.

// trouble is what is kept about one VM between its starts.
type trouble struct {
	// Since is when the present trouble began; zero when there is none.
	Since time.Time `json:"since"`
	// Last is when a start was last begun, or something last went wrong.
	Last time.Time `json:"last"`
	// Error is the latest thing that went wrong.
	Error string `json:"error,omitempty"`
}

const (
	// settled is how long a VM has to stay up for its trouble to be over,
	// and how soon it has to stop to count as never having run. A guest
	// takes about this long to boot, so one that ran anything outlives it.
	settled = 10 * time.Second
	// staleTrouble is how long after the last start trouble is forgotten:
	// the host was down, or the VM was stopped. It has to be longer than
	// the longest wait below plus the time the commands may take.
	staleTrouble = 10 * time.Minute
	// blindWait is the wait before every start when the note cannot be
	// kept, so that not knowing never means a try every few seconds.
	blindWait = 15 * time.Second
)

// troubleWait is how long a start waits, by how long the trouble has lasted.
// The first minute is tried at systemd's own pace, since most trouble is
// over by then.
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

// begin is called at a start, before anything else. It returns how long to
// wait first.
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

// went is called when something went wrong: a command failed, or the VM
// stopped too soon.
func (t *trouble) went(now time.Time, what string) {
	if t.Since.IsZero() || t.Since.After(now) {
		t.Since = now
	}
	// The note is fresh as of now, not as of the start that led here: a VM
	// held to its guest's report may run for long before it stops without
	// one, and the trouble is not to be forgotten for that.
	t.Last = now
	t.Error = what
}

// over is called when the VM has stayed up.
func (t *trouble) over() { t.Since, t.Error = time.Time{}, "" }

// readTrouble returns what is kept at path, and whether anything is. A note
// that cannot be read is no note.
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

// noteTrouble changes the note at path. A note that cannot be kept is said
// on stderr and reported, and never stops what the caller is doing.
func noteTrouble(e env, path string, change func(*trouble)) (trouble, bool) {
	t, _ := readTrouble(path)
	change(&t)
	if err := t.write(path); err != nil {
		_, _ = e.stderr.Write([]byte("spawnah: keeping the note of the VM's trouble: " + err.Error() + "\n"))
		return t, false
	}
	return t, true
}
