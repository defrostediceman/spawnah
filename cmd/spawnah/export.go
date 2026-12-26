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

const exportUsage = "usage: spawnah export [-f FILE] [-l KEY=VALUE] [-e ENV] [--arch ARCH] [--base-dir DIR] [-o DIR] [NAME...]"

// cmdExport prints, or writes under a directory, the spec as plain systemd
// files: networkd's for networks, nspawn's for containers and a vmspawn
// service for each VM. It starts and loads nothing.
func cmdExport(e env, args []string) int {
	if slices.ContainsFunc(args, func(a string) bool {
		name, _, _ := strings.Cut(a, "=")
		return name == "--replace" || name == "-replace"
	}) {
		return e.fail(errors.New("export: --replace is gone: export into a new directory, and bring the old one up to date with rsync, as docs/export.md shows"))
	}
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	out := fs.String("o", "", "write the files under this directory, at their paths on a host, instead of printing them")
	arch := fs.String("arch", "amd64", "the architecture of the host the files are for, amd64 or arm64")
	baseDir := fs.String("base-dir", "", "the directory on the host the files are for that relative paths in the spec start from")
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
	if *arch != "amd64" && *arch != "arm64" {
		return e.fail(hint.New(fmt.Sprintf("export: --arch %q", *arch), "want amd64 or arm64; "+exportUsage))
	}
	if *baseDir != "" && (!filepath.IsAbs(*baseDir) || filepath.Clean(*baseDir) != *baseDir) {
		return e.fail(hint.New(fmt.Sprintf("export: --base-dir %q", *baseDir), `want a full path on the host, with no ".." and no "/" at its end`))
	}
	cfg, notes, err := config.LoadPortable(*file, *baseDir)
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
	}, export.Options{AuthFile: cfg.AuthFile, Arch: *arch, Notes: notes, Contained: inContainer(e.dataRoot)})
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
			if f.Link != "" {
				f.Content = "# A link, which enables the unit: ln -s " + f.Link + " " + f.Path + "\n"
			}
			fmt.Fprintf(e.stdout, "# %s\n%s", f.Path, f.Content)
		}
	} else if err := writeExport(*out, files); err != nil {
		return e.fail(err)
	}
	return exitOK
}

// inContainer is whether the files under root, or the host's, are those that
// podman or docker puts in each of its containers.
func inContainer(root string) bool {
	for _, p := range []string{"run/.containerenv", ".dockerenv"} {
		if _, err := os.Lstat(filepath.Join("/", root, p)); err == nil {
			return true
		}
	}
	return false
}

// writeExport writes the files under dir, refusing to write over any file
// there: all are checked before the first is written.
func writeExport(dir string, files []export.File) error {
	for _, f := range files {
		path := filepath.Join(dir, f.Path)
		if _, err := os.Lstat(path); err == nil {
			return hint.New(fmt.Sprintf("export: %s is there already", path), "export into a new or empty directory: docs/export.md shows how to bring an older export up to date with it")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, f := range files {
		if err := putFile(dir, f); err != nil {
			return err
		}
	}
	return nil
}

// putFile puts a file in place whole, or makes a link.
func putFile(dir string, f export.File) error {
	path := filepath.Join(dir, f.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // as /etc/systemd's are
		return err
	}
	if f.Link != "" {
		return os.Symlink(f.Link, path)
	}
	// One name, so that the next run clears what a killed one left.
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	w, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) //nolint:gosec // as /etc/systemd's are
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // gone once renamed
	_, err = w.WriteString(f.Content)
	if err == nil {
		err = w.Chmod(0o644)
	}
	if err == nil {
		err = w.Sync()
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
