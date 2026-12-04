// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"strconv"
	"strings"
)

// Size is a byte count written in the spec as "512M", "4G", "1T" (binary units).
type Size uint64

const (
	KiB Size = 1 << 10
	MiB Size = 1 << 20
	GiB Size = 1 << 30
	TiB Size = 1 << 40
)

func ParseSize(s string) (Size, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := Size(1)
	switch t[len(t)-1] {
	case 'K', 'k':
		mult = KiB
	case 'M', 'm':
		mult = MiB
	case 'G', 'g':
		mult = GiB
	case 'T', 't':
		mult = TiB
	}
	if mult != 1 {
		t = t[:len(t)-1]
	}
	n, err := strconv.ParseUint(t, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: want a number with K, M, G or T, such as 512M or 4G", s)
	}
	v := Size(n) * mult
	if n != 0 && v/mult != Size(n) {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return v, nil
}

func (s *Size) UnmarshalText(b []byte) error {
	v, err := ParseSize(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}

func (s Size) String() string {
	switch {
	case s >= TiB && s%TiB == 0:
		return fmt.Sprintf("%dT", s/TiB)
	case s >= GiB && s%GiB == 0:
		return fmt.Sprintf("%dG", s/GiB)
	case s >= MiB && s%MiB == 0:
		return fmt.Sprintf("%dM", s/MiB)
	case s >= KiB && s%KiB == 0:
		return fmt.Sprintf("%dK", s/KiB)
	}
	return strconv.FormatUint(uint64(s), 10)
}
