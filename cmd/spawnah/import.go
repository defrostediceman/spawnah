// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/image"
)

const importUsage = "usage: spawnah import [--digest sha256:HEX] [--size BYTES] [--json] FILE"

// cmdImport takes a raw or qcow2 disk file into the store, by its sha256, for
// a VM's disk_import.
func cmdImport(e env, args []string) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	digest := fs.String("digest", "", "the file's sha256, which must match")
	size := fs.Int64("size", -1, "the file's size in bytes, which must match")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if fs.NArg() != 1 {
		return e.fail(hint.New("import takes one disk file", importUsage))
	}
	sizeGiven := false
	fs.Visit(func(f *flag.Flag) { sizeGiven = sizeGiven || f.Name == "size" })
	if sizeGiven && *size < 0 {
		return e.fail(hint.New(fmt.Sprintf("--size %d: a size is not negative", *size), importUsage))
	}
	if !e.root {
		return e.fail(hint.New("import must be run as root", "run it with sudo"))
	}
	unlock, err := image.Lock(e.cacheDir, false)
	if err != nil {
		return e.fail(err)
	}
	defer unlock()
	ctx := context.Background()
	src := fs.Arg(0)
	got, err := image.Import(e.cacheDir, src, *digest, *size, func(path, format string) error {
		err := checkFormat(ctx, e.run, path, format)
		if err == nil {
			return nil
		}
		// Checked on the copy, but said of the file given.
		msg := strings.ReplaceAll(err.Error(), path, src)
		if h := hint.Of(err); h != "" {
			return hint.New(msg, "%s", strings.ReplaceAll(h, path, src))
		}
		return errors.New(msg)
	})
	if err != nil {
		return e.fail(err)
	}
	if *asJSON {
		if err := writeJSON(e.stdout, struct {
			Digest string `json:"digest"`
			Size   uint64 `json:"size"`
		}{got.Digest, got.Size}); err != nil {
			return e.fail(err)
		}
		return exitOK
	}
	fmt.Fprintf(e.stdout, "%s  %s\n", got.Digest, config.Size(got.Size))
	return exitOK
}
