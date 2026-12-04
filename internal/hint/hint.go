// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package hint attaches to an error the thing to do about it, so the command
// line can print one line for the cause and one for the next step.
package hint

import (
	"errors"
	"fmt"
)

type hinted struct {
	err  error
	hint string
}

func (h *hinted) Error() string { return h.err.Error() }
func (h *hinted) Unwrap() error { return h.err }

// Wrap returns err with a hint. A nil err stays nil.
func Wrap(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	return &hinted{err: err, hint: fmt.Sprintf(format, args...)}
}

// New is Wrap around a new error with the given message.
func New(msg, format string, args ...any) error {
	return Wrap(errors.New(msg), format, args...)
}

// Of returns the hint closest to the cause, or "" if err carries none.
func Of(err error) string {
	found := ""
	for err != nil {
		if h, ok := err.(*hinted); ok { //nolint:errorlint // walking the chain by hand, one link at a time
			found = h.hint
		}
		err = errors.Unwrap(err)
	}
	return found
}
