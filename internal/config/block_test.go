// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestBlock(t *testing.T) {
	spec := func(rest string) string {
		return "project=\"lab\"\n[network.lan]\nsubnet=\"10.9.0.0/24\"\n" + rest
	}
	for block, want := range map[string]string{
		``:   "[]",
		`[]`: "[]",
		`["private", "host", "192.0.2.0/24", "host"]`: "[192.0.2.0/24 host private]",
	} {
		rest := ""
		if block != "" {
			rest = "block = " + block + "\nmode = \"routed\"\n"
		}
		c, err := Parse(spec(rest), ".")
		if err != nil || fmt.Sprint(c.Networks["lan"].Block) != want {
			t.Errorf("%s: %v, %v; want %s", block, c, err, want)
		}
	}
	many := strings.Repeat(`"host",`, MaxBlock+1)
	for rest, want := range map[string]string{
		`block = ["lan"]`:                                `network.lan: block: "lan": want an IPv4 network, such as 192.0.2.0/24, "private" or "host"`,
		`block = [""]`:                                   `want an IPv4 network`,
		`block = ["Host"]`:                               `want an IPv4 network`,
		`block = ["192.0.2.0/24,host"]`:                  `want an IPv4 network`,
		`block = ["192.0.2.0/33"]`:                       `want an IPv4 network`,
		`block = ["192.0.2.7"]`:                          `one address is 192.0.2.7/32`,
		`block = ["192.0.2.7/24"]`:                       `host bits set; the network address is 192.0.2.0/24`,
		`block = ["fd00::/8"]`:                           `only IPv4 is supported`,
		`block = ["::ffff:192.0.2.0/120"]`:               `only IPv4 is supported`,
		`block = ["fd00::1"]`:                            `only IPv4 is supported`,
		`block = ["127.0.0.0/8"]`:                        `"host" is all of its others`,
		`block = [` + many + `]`:                         `65 entries; at most 64`,
		"mode = \"isolated\"\nblock = [\"private\"]":     `block: an isolated network's guests`,
		"[network.s]\nmode=\"switch\"\nblock=[\"host\"]": `block: a switch's guests`,
	} {
		if _, err := Parse(spec(rest+"\n"), "."); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", rest, err, want)
		}
	}
}

func TestParseBlock(t *testing.T) {
	host, nets, err := ParseBlock([]string{"192.168.4.0/24", "private", "192.0.2.0/24", "192.0.2.128/25"})
	if err != nil || host {
		t.Fatalf("host %v, %v", host, err)
	}
	if got, want := fmt.Sprint(nets), "[10.0.0.0/8 100.64.0.0/10 172.16.0.0/12 169.254.0.0/16 192.168.0.0/16 192.0.2.0/24]"; got != want {
		t.Errorf("networks %s, want %s", got, want)
	}
	if host, nets, err := ParseBlock([]string{"host", "0.0.0.0/0", "private"}); err != nil || !host || !slices.Equal(nets, nets[:1]) || nets[0].Bits() != 0 {
		t.Errorf("host %v, networks %v, %v", host, nets, err)
	}
}
