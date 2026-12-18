// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The spawnah authors

package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
)

// cmdConfig prints the spec as spawnah reads it: each VM's template filled in,
// as one spec with none. Only a spec that is valid is printed.
func cmdConfig(e env, args []string) int {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if fs.NArg() != 0 {
		return e.fail(hint.New(fmt.Sprintf("config: unexpected argument %q", fs.Arg(0)), "usage: spawnah config [-f FILE]"))
	}
	if _, err := config.Load(*file); err != nil {
		return e.fail(specError(*file, err))
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		return e.fail(err)
	}
	out, err := config.Expanded(string(data))
	if err != nil {
		return e.fail(specError(*file, err))
	}
	fmt.Fprint(e.stdout, out)
	return exitOK
}
