// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var updatePackaging = flag.Bool("update", false, "write the completion scripts and manual page under packaging/")

// The files the RPM installs are made from the same table as spawnah
// completion prints: go test ./cmd/spawnah -run TestPackagingFiles -update
// writes them again.
func TestPackagingFiles(t *testing.T) {
	for file, gen := range map[string]func(io.Writer){
		"completions/spawnah.bash": bashCompletion,
		"completions/_spawnah":     zshCompletion,
		"completions/spawnah.fish": fishCompletion,
		"spawnah.1":                manPage,
	} {
		var b bytes.Buffer
		gen(&b)
		path := filepath.Join("..", "..", "packaging", file)
		if *updatePackaging {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil { //nolint:gosec // installed world-readable
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path) //nolint:gosec // a fixed path in the repository
		if err != nil || !bytes.Equal(got, b.Bytes()) {
			t.Errorf("packaging/%s is not what the code makes (%v); run: go test ./cmd/spawnah -run TestPackagingFiles -update", file, err)
		}
	}
}

// Each command's flags in the table are the ones it parses, and take a
// value where it parses one. The commands with no flags in the table
// parse none: only cmdSpec, cmdImport and cmdUpdate have a flag.FlagSet.
func TestCompletionFlags(t *testing.T) {
	// flag's -h lists each as "  -name" and, for one that takes a value,
	// its type.
	flagRe := regexp.MustCompile(`(?m)^  -(\S+)( \S+)?(?:\t|$)`)
	for _, c := range cliCommands {
		if c.flags == nil {
			continue
		}
		f := newFixture(t)
		f.env.root = true
		run(f.env, []string{c.name, "-h"})
		var parsed []string
		for _, m := range flagRe.FindAllStringSubmatch(f.out.String(), -1) {
			parsed = append(parsed, m[1]+map[bool]string{true: "=", false: ""}[m[2] != ""])
		}
		var table []string
		for _, fl := range c.flags {
			table = append(table, strings.TrimLeft(fl.name, "-")+map[bool]string{true: "=", false: ""}[fl.arg != ""])
		}
		slices.Sort(parsed)
		slices.Sort(table)
		if !slices.Equal(parsed, table) {
			t.Errorf("%s: the table has %v, the command parses %v", c.name, table, parsed)
		}
	}
}

// The table has every command of the usage text, and only podman's names
// and help besides.
func TestCompletionCommands(t *testing.T) {
	var table, listed []string
	for _, c := range cliCommands {
		table = append(table, c.name)
		if strings.ContainsAny(c.about, `\[]:`) {
			t.Errorf("%s: %q has a character the shells' quoting does not cover", c.name, c.about)
		}
		for _, f := range c.flags {
			if strings.ContainsAny(f.about, `\[]:`) {
				t.Errorf("%s %s: %q has a character the shells' quoting does not cover", c.name, f.name, f.about)
			}
		}
	}
	for _, u := range usageSection("Commands") {
		listed = append(listed, u[0])
		if !slices.Contains(table, u[0]) {
			t.Errorf("%s is in the usage text but not the table", u[0])
		}
	}
	for _, name := range table {
		if !slices.Contains(listed, name) && !slices.Contains([]string{"image", "rmi", "help"}, name) {
			t.Errorf("%s is in the table but not the usage text", name)
		}
	}
	f := newFixture(t)
	if code := run(f.env, []string{"completion", "tcsh"}); code != exitError {
		t.Errorf("completion tcsh: %d", code)
	}
	f.out.Reset()
	if code := run(f.env, []string{"completion", "bash"}); code != exitOK || !strings.Contains(f.out.String(), "complete -F _spawnah spawnah") {
		t.Errorf("completion bash: %d\n%s", code, f.out)
	}
}
