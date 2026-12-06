// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"time"
)

// Duration is a length of time written in the spec as "90m", "7h" or
// "6h30m", in whole seconds.
type Duration time.Duration

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil || v <= 0 || v%time.Second != 0 {
		return fmt.Errorf("invalid time %q: want whole hours, minutes or seconds, such as 7h or 90m", string(b))
	}
	*d = Duration(v)
	return nil
}

func (d Duration) String() string { return time.Duration(d).String() }
