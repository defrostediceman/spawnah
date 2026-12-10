// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// cmdImages lists, prunes or removes the cached base disks and unpacked
// container images.
func cmdImages(e env, args []string) int {
	prune := len(args) == 1 && args[0] == "prune"
	rm := len(args) > 0 && args[0] == "rm"
	switch {
	case rm && len(args) == 1:
		return e.fail(hint.New("images rm needs the disks or unpacked images to remove", "name them as spawnah images lists them, or by the start of the name"))
	case len(args) > 0 && !prune && !rm:
		return e.fail(hint.New(fmt.Sprintf("unexpected argument %q", args[0]), "spawnah images, spawnah images prune, or spawnah images rm DISK..."))
	}
	if !e.root {
		return e.fail(hint.New("images must be run as root", "run it with sudo"))
	}
	if prune || rm {
		// Alone in the cache: an `up` that has asked for a disk and not yet
		// written the unit that records it would lose the disk to this.
		unlock, err := image.Lock(e.cacheDir, true)
		if errors.Is(err, image.ErrBusy) {
			return e.fail(hint.New("a spawnah up or refresh is running and may be using a disk nothing records yet", "run it again when that has finished"))
		}
		if err != nil {
			return e.fail(err)
		}
		defer unlock()
	}
	cached, err := image.List(e.cacheDir)
	if err != nil {
		return e.fail(err)
	}
	trees, err := image.Trees(e.cacheDir)
	if err != nil {
		return e.fail(err)
	}
	imports, err := image.Imports(e.cacheDir)
	if err != nil {
		return e.fail(err)
	}
	guests, err := host.DiscoverGuests(e.unitDir)
	if err != nil {
		return e.fail(err)
	}
	users := map[string][]string{}
	var unrecorded []string
	for _, x := range guests {
		if x.Kind == resource.KindContainer {
			if x.Base != "" {
				users[x.Base] = append(users[x.Base], x.Project+"/"+x.Name)
			}
			continue
		}
		// A VM whose disk is a copy of a file came from no cached disk.
		var spec resource.VM
		if json.Unmarshal([]byte(x.Spec), &spec) == nil && spec.DiskImport != "" {
			name := importName(spec.DiskImport)
			users[name] = append(users[name], x.Project+"/"+x.Name)
			continue
		}
		if spec.DiskFrom != "" {
			continue
		}
		if x.Base == "" {
			unrecorded = append(unrecorded, x.Project+"/"+x.Name)
			continue
		}
		users[x.Base] = append(users[x.Base], x.Project+"/"+x.Name)
	}
	sort.Strings(unrecorded)
	// A VM made before its disk's origin was recorded has a disk here that
	// nothing points at.
	legacy := ""
	if len(unrecorded) > 0 {
		legacy = fmt.Sprintf("Made by an older spawnah, which did not record the disk a VM was copied from: %s. "+
			"That disk counts as unused. The VMs are not affected; replacing one builds its disk again and puts it on record.\n",
			strings.Join(unrecorded, ", "))
	}

	if rm {
		// Every name is settled before anything is removed, so a mistake in
		// one removes none.
		type entry struct {
			name, what, kind string
		}
		var all []entry
		for _, c := range cached {
			all = append(all, entry{c.Name, describeImage(c), "disk"})
		}
		for _, t := range trees {
			all = append(all, entry{t.Name, describeTree(t), "tree"})
		}
		for _, i := range imports {
			all = append(all, entry{importName(i.Digest), "imported " + config.Size(i.Size).String(), "import"})
		}
		var chosen []entry
		for _, want := range args[1:] {
			want = strings.TrimPrefix(want, "sha256:")
			var found []entry
			for _, c := range all {
				if c.name == want || (len(want) >= 4 && strings.HasPrefix(c.name, want)) {
					found = append(found, c)
				}
			}
			switch {
			case len(found) == 0:
				return e.fail(hint.New(fmt.Sprintf("no cached disk, unpacked image or import is named %s", want), "spawnah images lists them; the start of a name will do, from four characters"))
			case len(found) > 1:
				return e.fail(hint.New(fmt.Sprintf("%d cached disks, unpacked images or imports have names starting %s", len(found), want), "give more of the name"))
			case len(users[found[0].name]) > 0 && found[0].kind == "import":
				return e.fail(hint.New(
					fmt.Sprintf("%s is an imported disk VMs were copied from: %s", found[0].name, strings.Join(users[found[0].name], ", ")),
					"nothing was removed"))
			case len(users[found[0].name]) > 0 && found[0].kind == "tree":
				return e.fail(hint.New(
					fmt.Sprintf("%s is an image containers run from: %s", found[0].name, strings.Join(users[found[0].name], ", ")),
					"nothing was removed"))
			case len(users[found[0].name]) > 0:
				return e.fail(hint.New(
					fmt.Sprintf("%s is a disk VMs were copied from: %s", found[0].name, strings.Join(users[found[0].name], ", ")),
					"it is kept for the next VM like it; nothing was removed"))
			}
			if !slices.ContainsFunc(chosen, func(c entry) bool { return c.name == found[0].name }) {
				chosen = append(chosen, found[0])
			}
		}
		for _, c := range chosen {
			remove := image.Remove
			switch c.kind {
			case "tree":
				remove = image.RemoveTree
			case "import":
				remove = func(dir, name string) error { return image.RemoveImport(dir, "sha256:"+name) }
			}
			if err := remove(e.cacheDir, c.name); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(e.stdout, "removed %s  %s\n", c.name, c.what)
		}
		fmt.Fprint(e.stdout, legacy)
		return exitOK
	}

	if prune {
		var freed uint64
		n := 0
		for _, c := range cached {
			if len(users[c.Name]) > 0 {
				continue
			}
			if err := image.Remove(e.cacheDir, c.Name); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(e.stdout, "removed %s  %s\n", c.Name, describeImage(c))
			freed += c.OnDisk
			n++
		}
		nt := 0
		for _, t := range trees {
			if len(users[t.Name]) > 0 {
				continue
			}
			if err := image.RemoveTree(e.cacheDir, t.Name); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(e.stdout, "removed %s  %s\n", t.Name, describeTree(t))
			freed += t.OnDisk
			nt++
		}
		ni := 0
		for _, i := range imports {
			if len(users[importName(i.Digest)]) > 0 {
				continue
			}
			if err := image.RemoveImport(e.cacheDir, i.Digest); err != nil {
				return e.fail(err)
			}
			fmt.Fprintf(e.stdout, "removed %s  imported %s\n", importName(i.Digest), config.Size(i.Size))
			freed += i.OnDisk
			ni++
		}
		left, err := image.Leftovers(e.cacheDir)
		if err != nil {
			return e.fail(err)
		}
		fmt.Fprintf(e.stdout, "%d disk(s) removed, %s freed; %d kept.\n", n, roughly(freed), len(cached)-n)
		if len(trees) > 0 {
			fmt.Fprintf(e.stdout, "%d unpacked image(s) removed; %d kept.\n", nt, len(trees)-nt)
		}
		if len(imports) > 0 {
			fmt.Fprintf(e.stdout, "%d imported disk(s) removed; %d kept.\n", ni, len(imports)-ni)
		}
		if left > 0 {
			fmt.Fprintf(e.stdout, "%d leftover(s) of builds that did not finish removed.\n", left)
		}
		fmt.Fprint(e.stdout, legacy)
		return exitOK
	}

	if len(cached) == 0 && len(trees) == 0 && len(imports) == 0 {
		fmt.Fprintln(e.stdout, "No disks are cached.")
		return exitOK
	}
	if len(cached) == 0 {
		if code := e.listTrees(trees, users, false); code != exitOK {
			return code
		}
		return e.listImports(imports, users, len(trees) > 0)
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "DISK\tIMAGE\tSIZE\tON DISK\tBUILT\tVMS")
	for _, c := range cached {
		names := "-"
		if u := users[c.Name]; len(u) > 0 {
			sort.Strings(u)
			names = strings.Join(u, ", ")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", c.Name, describeImage(c),
			config.Size(c.Size), roughly(c.OnDisk), c.Built.Format("2006-01-02 15:04"), names)
	}
	if err := w.Flush(); err != nil {
		return e.fail(err)
	}
	if legacy != "" {
		fmt.Fprint(e.stdout, "\n"+legacy)
	}
	if code := e.listTrees(trees, users, true); code != exitOK {
		return code
	}
	return e.listImports(imports, users, true)
}

// importName is how images names an import: the hex of its digest.
func importName(digest string) string { return strings.TrimPrefix(digest, "sha256:") }

func (e env) listImports(imports []image.Imported, users map[string][]string, after bool) int {
	if len(imports) == 0 {
		return exitOK
	}
	if after {
		fmt.Fprintln(e.stdout)
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "IMPORTED\tSIZE\tON DISK\tADDED\tVMS")
	for _, i := range imports {
		names := "-"
		if u := users[importName(i.Digest)]; len(u) > 0 {
			sort.Strings(u)
			names = strings.Join(u, ", ")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", i.Digest, config.Size(i.Size), roughly(i.OnDisk), i.Added.Format("2006-01-02 15:04"), names)
	}
	if err := w.Flush(); err != nil {
		return e.fail(err)
	}
	return exitOK
}

func (e env) listTrees(trees []image.Tree, users map[string][]string, after bool) int {
	if len(trees) == 0 {
		return exitOK
	}
	if after {
		fmt.Fprintln(e.stdout)
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "UNPACKED\tIMAGE\tON DISK\tUNPACKED AT\tCONTAINERS")
	for _, t := range trees {
		names := "-"
		if u := users[t.Name]; len(u) > 0 {
			sort.Strings(u)
			names = strings.Join(u, ", ")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.Name, describeTree(t), roughly(t.OnDisk), t.Built.Format("2006-01-02 15:04"), names)
	}
	if err := w.Flush(); err != nil {
		return e.fail(err)
	}
	return exitOK
}

func describeTree(t image.Tree) string {
	d := strings.TrimPrefix(t.Digest, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return t.Image + " @" + d
}

func describeImage(c image.Cached) string {
	if c.Image == "" {
		return "(not recorded)"
	}
	s := c.Image
	var extra []string
	if c.Options.Filesystem != "" {
		extra = append(extra, c.Options.Filesystem)
	}
	if c.Options.Bootloader != "" {
		extra = append(extra, c.Options.Bootloader)
	}
	if c.Options.Composefs {
		extra = append(extra, "composefs")
	}
	if len(c.Options.KernelArgs) > 0 {
		extra = append(extra, strings.Join(c.Options.KernelArgs, " "))
	}
	if len(extra) > 0 {
		s += " [" + strings.Join(extra, ", ") + "]"
	}
	return s
}

// roughly is a number of bytes to the nearest tenth of a gibibyte, or
// mebibyte below one: space taken on disk is not a round figure.
func roughly(n uint64) string {
	if n >= uint64(config.GiB) {
		return fmt.Sprintf("%.1fG", float64(n)/float64(config.GiB))
	}
	return fmt.Sprintf("%.0fM", float64(n)/float64(config.MiB))
}
