// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/export"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const exportUsage = "usage: spawnah export [-f FILE] [-l KEY=VALUE] [-e ENV] [-o DIR] [NAME...]"

// cmdExport prints, or writes under a directory, the spec as plain systemd
// files: networkd's for networks, nspawn's for containers and a vmspawn
// service for each VM. It changes nothing on the host.
func cmdExport(e env, args []string) int {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	out := fs.String("o", "", "write the files under this directory, at their paths on a host, instead of printing them")
	fs.Var((*names)(&e.selector), "l", "only the VMs and containers with this label, as key=value; may be given more than once")
	fs.Func("e", "only the VMs of this environment, as -l env=NAME", func(v string) error {
		if v == "" || strings.Contains(v, "=") {
			return fmt.Errorf("%q: want an environment's name", v)
		}
		e.selector = append(e.selector, config.EnvLabel+"="+v)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	cfg, err := config.Load(*file)
	if err != nil {
		return e.fail(specError(*file, err))
	}
	if err := e.checkSelector(cfg); err != nil {
		return e.fail(err)
	}
	all := resource.FromConfig(cfg)
	named := fs.Args()
	for _, n := range named {
		if !slices.ContainsFunc(all, func(r resource.Resource) bool { return r.Name == n || r.ID() == n }) {
			return e.fail(hint.New(fmt.Sprintf("export: the spec has no VM, container or network %q", n), exportUsage))
		}
	}
	files, warnings, err := export.Render(all, func(r resource.Resource) bool {
		if !e.picked(cfg, r.Kind, r.Name) {
			return false
		}
		return len(named) == 0 || slices.Contains(named, r.Name) || slices.Contains(named, r.ID())
	})
	// Whatever happens next.
	defer func() {
		for _, w := range warnings {
			fmt.Fprintf(e.stderr, "warning: %s\n", w)
		}
	}()
	if err != nil {
		return e.fail(err)
	}
	if *out == "" {
		for i, f := range files {
			if i > 0 {
				fmt.Fprintln(e.stdout)
			}
			fmt.Fprintf(e.stdout, "# %s\n%s", f.Path, f.Content)
		}
	} else if err := writeExport(*out, files); err != nil {
		return e.fail(err)
	}
	return exitOK
}

// writeExport writes the files under dir, refusing to write over any file
// there: all are checked before the first is written.
func writeExport(dir string, files []export.File) error {
	for _, f := range files {
		path := filepath.Join(dir, f.Path)
		if _, err := os.Lstat(path); err == nil {
			return hint.New(fmt.Sprintf("export: %s is there already", path), "export into an empty directory, or remove the file first")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // as /etc/systemd's are
			return err
		}
		w, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // as /etc/systemd's are
		if err != nil {
			return err
		}
		_, err = w.WriteString(f.Content)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}
