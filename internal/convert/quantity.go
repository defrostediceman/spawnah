// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package convert

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
)

var quantityRe = regexp.MustCompile(`^([+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+))(Ki|Mi|Gi|Ti|Pi|Ei|n|u|m|k|M|G|T|P|E|[eE][+-]?[0-9]+)?$`)

var suffixes = map[string]float64{
	"": 1, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15, "E": 1e18,
	"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50, "Ei": 1 << 60,
}

// parseQuantity reads a Kubernetes quantity, such as 512Mi, 1.5G or 250m.
func parseQuantity(s string) (float64, error) {
	m := quantityRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%q: not a quantity", s)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	// A fraction is a division, so that 500m is 0.5 exactly as a float
	// can be.
	var v float64
	switch m[2] {
	case "n":
		v = n / 1e9
	case "u":
		v = n / 1e6
	case "m":
		v = n / 1e3
	default:
		mult, ok := suffixes[m[2]]
		if !ok {
			exp, err := strconv.Atoi(m[2][1:])
			if err != nil {
				return 0, err
			}
			if exp < 0 {
				v = n / math.Pow10(-exp)
				break
			}
			mult = math.Pow10(exp)
		}
		v = n * mult
	}
	if math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, fmt.Errorf("%q: out of range", s)
	}
	return v, nil
}
