// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/defrostediceman/spawnah/internal/convert"
	"github.com/defrostediceman/spawnah/internal/hint"
)

const convertUsage = "usage: spawnah convert [--project NAME] FILE|-"

// cmdConvert prints podman kube YAML, from a file or standard input, as a
// spawnah spec, and on standard error what is not converted. It reads only
// that file: nothing of podman's or the host's.
func cmdConvert(e env, args []string) int {
	fs := flag.NewFlagSet("convert", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	project := fs.String("project", "", "the spec's project, in place of the first pod's name")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	if fs.NArg() != 1 {
		return e.fail(hint.New("convert takes one file, or - for standard input",
			"podman kube generate POD | spawnah convert -; "+convertUsage))
	}
	file := fs.Arg(0)
	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(e.stdin)
	} else {
		data, err = os.ReadFile(file) //nolint:gosec // the file the user named
	}
	if err != nil {
		return e.fail(fmt.Errorf("convert: %w", err))
	}
	res, err := convert.Convert(data, convert.Options{Project: *project})
	// What it found is told whatever happens: why there was nothing to
	// convert, for one.
	defer func() {
		for _, w := range res.Warnings {
			fmt.Fprintf(e.stderr, "warning: %s\n", w)
		}
	}()
	if errors.Is(err, convert.ErrNothing) {
		return e.fail(hint.Wrap(fmt.Errorf("convert: %s: %w", file, err), "podman kube generate POD writes a pod's YAML"))
	}
	if err != nil {
		return e.fail(fmt.Errorf("convert: %s: %w", file, err))
	}
	if _, err := e.stdout.Write(res.TOML); err != nil {
		return e.fail(err)
	}
	return exitOK
}
