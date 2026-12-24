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

const exportUsage = "usage: spawnah export [-f FILE] [-l KEY=VALUE] [-e ENV] [--arch ARCH] [--base-dir DIR] [-o DIR [--replace]] [NAME...]"

// cmdExport prints, or writes under a directory, the spec as plain systemd
// files: networkd's for networks, nspawn's for containers and a vmspawn
// service for each VM. It starts and loads nothing.
func cmdExport(e env, args []string) int {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	file := fs.String("f", defaultSpec, "spec file")
	out := fs.String("o", "", "write the files under this directory, at their paths on a host, instead of printing them")
	replace := fs.Bool("replace", false, "with -o, write over the files an earlier export wrote, and remove those the spec no longer has")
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
	if *replace && *out == "" {
		return e.fail(hint.New("export: --replace needs -o DIR", "printed files replace nothing; "+exportUsage))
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
	} else if *replace {
		whole := len(named) == 0 && len(e.selector) == 0
		if err := e.replaceExport(*out, cfg.Project, files, whole); err != nil {
			return e.fail(err)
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
			return hint.New(fmt.Sprintf("export: %s is there already", path), "export into an empty directory, or remove the file first")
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

// replaceExport makes the project's files under dir the ones given. It writes
// only over files that an earlier export wrote for the project and nobody has
// changed since: every one is looked at before the first is written. With
// whole, it also removes such files for what the spec no longer has.
func (e env) replaceExport(dir, project string, files []export.File, whole bool) error {
	var write []export.File
	var refused, remove []string
	same := map[string]bool{}
	wanted := map[string]bool{}
	for _, f := range files {
		wanted[f.Path] = true
		path := filepath.Join(dir, f.Path)
		if target, err := os.Readlink(path); f.Link != "" && err == nil {
			if target == f.Link {
				same[f.Path] = true
			} else {
				refused = append(refused, path+" is a link to "+target)
			}
			continue
		}
		content, ok, err := export.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			write = append(write, f)
			continue
		}
		if err != nil {
			return err
		}
		if f.Link != "" {
			refused = append(refused, path+" is not a link")
			continue
		}
		if ok && content == f.Content {
			same[f.Path] = true
			continue
		}
		var o export.Origin
		if ok {
			o, ok = export.ReadOrigin(content)
		}
		if why := notOurs(o, ok, project); why != "" {
			refused = append(refused, path+" "+why)
			continue
		}
		write = append(write, f)
	}
	// An older export's .nspawn file would be read in place of the settings
	// a container's start now makes: it goes, even for some guests alone.
	older := map[string]bool{}
	for _, f := range files {
		p, ok := strings.CutSuffix(f.Path, ".nspawn.in")
		if !ok {
			continue
		}
		p += ".nspawn"
		content, ok, err := export.ReadFile(filepath.Join(dir, p))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var o export.Origin
		if ok {
			o, ok = export.ReadOrigin(content)
		}
		if why := notOurs(o, ok, project); why != "" {
			refused = append(refused, filepath.Join(dir, p)+" "+why+", and nspawn would read it in place of the settings made at each start")
			continue
		}
		older[p] = true
	}
	if len(refused) > 0 {
		return hint.New("export: nothing was written: "+strings.Join(refused, "; "),
			"look at what is in each and remove it, or move it away, then export again")
	}
	if whole {
		found, err := export.Find(dir, project)
		if err != nil {
			return err
		}
		for _, f := range found {
			if wanted[f.Path] {
				continue
			}
			if f.Doubtful {
				fmt.Fprintf(e.stderr, "left %s: the spec has no such guest to start at boot, and nothing says spawnah export made it; if it did, remove it by hand\n", filepath.Join(dir, f.Path))
				continue
			}
			// Not in the way of anything: left, and said to be.
			if why := notOurs(f.Origin, true, project); why != "" {
				fmt.Fprintf(e.stderr, "left %s: the spec no longer has it, but it %s; remove it by hand\n", filepath.Join(dir, f.Path), why)
				continue
			}
			remove = append(remove, f.Path)
		}
		if len(files) == 0 && len(remove) > 0 {
			return hint.New(fmt.Sprintf("export: the spec defines nothing, and project %s has files under %s", project, dir),
				"check that it is the right spec; to be rid of them, remove them by hand")
		}
	}

	for p := range older {
		if !slices.Contains(remove, p) {
			remove = append(remove, p)
		}
	}
	slices.Sort(remove)

	for _, f := range files {
		if same[f.Path] {
			fmt.Fprintf(e.stderr, "unchanged %s\n", filepath.Join(dir, f.Path))
		}
	}
	for _, f := range write {
		if err := putFile(dir, f); err != nil {
			return err
		}
		fmt.Fprintf(e.stderr, "wrote %s\n", filepath.Join(dir, f.Path))
	}
	for _, p := range remove {
		path := filepath.Join(dir, p)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Fprintf(e.stderr, "removed %s\n", path)
		if older[p] {
			machine := strings.TrimSuffix(filepath.Base(p), ".nspawn")
			fmt.Fprintf(e.stderr, "note: a root that an older export made has none of the image's own program, environment, directory and user: "+
				"to have it made again with them, stop %s, remove %s and start it again\n", export.ContainerUnit(machine), filepath.Join(export.MachinesDir, machine))
		}
		if in, ok := strings.CutSuffix(p, ".nspawn.in"); ok {
			// The settings its last start made, which nspawn would still read.
			made := filepath.Join(dir, export.RunSettingsDir, filepath.Base(in)+".nspawn")
			if content, ok, _ := export.ReadFile(made); ok {
				if o, ok := export.ReadOrigin(content); ok && o.Project == project && o.Kind == resource.KindContainer && madeAtStart(content, p) {
					if err := os.Remove(made); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					fmt.Fprintf(e.stderr, "removed %s\n", made)
				}
			}
		}
		if strings.HasSuffix(filepath.Dir(p), ".d") {
			// Kept if anything else is in it.
			_ = os.Remove(filepath.Dir(path))
		}
	}
	if len(write)+len(remove) > 0 {
		fmt.Fprintln(e.stderr, "Nothing was loaded or restarted. On the host these are for: systemctl daemon-reload, networkctl reload,")
		fmt.Fprintln(e.stderr, "then restart what changed, and stop what was removed.")
	}
	return nil
}

// madeAtStart is whether settings in /run are what the start script made
// from the file in: it has no checksum, but its second line names in.
func madeAtStart(content, in string) bool {
	_, rest, _ := strings.Cut(content, "\n")
	second, _, _ := strings.Cut(rest, "\n")
	from, ok := strings.CutPrefix(second, "# Made from ")
	return ok && strings.HasSuffix(strings.SplitN(from, ",", 2)[0], "/"+filepath.Base(in))
}

// notOurs is why export may not write over or remove a file, or empty.
func notOurs(o export.Origin, exported bool, project string) string {
	switch {
	case !exported:
		return "was not written by spawnah export"
	case o.Project != project:
		return "is project " + o.Project + "'s"
	case !o.Summed && o.Old:
		return "has no checksum, as spawnah 0.15.0 wrote none, so it may have been edited"
	case !o.Summed:
		return "has no checksum, which every export writes, so it was not written by export"
	case o.Edited:
		return "was edited since spawnah wrote it"
	}
	return ""
}
