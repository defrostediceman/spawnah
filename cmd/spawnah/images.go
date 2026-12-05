// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/image"
)

// cmdImages lists the cached base disks, or with "prune" removes the ones no
// VM on the host was copied from. Whether a disk is some VM's is read from
// the VMs' units, every project's, and never guessed from the files.
func cmdImages(e env, args []string) int {
	prune := len(args) == 1 && args[0] == "prune"
	if len(args) > 0 && !prune {
		return e.fail(hint.New(fmt.Sprintf("unexpected argument %q", args[0]), "spawnah images, or spawnah images prune"))
	}
	if !e.root {
		return e.fail(hint.New("images must be run as root", "run it with sudo"))
	}
	if prune {
		// Alone in the cache: an `up` that has asked for a disk and not yet
		// written the unit that records it would lose the disk to this.
		unlock, err := image.Lock(e.cacheDir, true)
		if errors.Is(err, image.ErrBusy) {
			return e.fail(hint.New("a spawnah up or refresh is running and may be using a disk nothing records yet", "run prune again when it has finished"))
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
	vms, err := host.DiscoverVMs(e.unitDir)
	if err != nil {
		return e.fail(err)
	}
	users := map[string][]string{}
	var unrecorded []string
	for _, x := range vms {
		if x.Base == "" {
			unrecorded = append(unrecorded, x.Project+"/"+x.Name)
			continue
		}
		users[x.Base] = append(users[x.Base], x.Project+"/"+x.Name)
	}
	sort.Strings(unrecorded)
	// A VM made before its disk's origin was recorded has a disk here that
	// nothing points at. Losing it from the cache costs that VM nothing now
	// and a build if it is ever replaced by the same image, so it is said
	// and not allowed to stand in the way.
	legacy := ""
	if len(unrecorded) > 0 {
		legacy = fmt.Sprintf("Made by an older spawnah, which did not record the disk a VM was copied from: %s. "+
			"That disk counts as unused. The VMs are not affected; replacing one builds its disk again and puts it on record.\n",
			strings.Join(unrecorded, ", "))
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
		left, err := image.Leftovers(e.cacheDir)
		if err != nil {
			return e.fail(err)
		}
		fmt.Fprintf(e.stdout, "%d disk(s) removed, %s freed; %d kept.\n", n, roughly(freed), len(cached)-n)
		if left > 0 {
			fmt.Fprintf(e.stdout, "%d leftover(s) of builds that did not finish removed.\n", left)
		}
		fmt.Fprint(e.stdout, legacy)
		return exitOK
	}

	if len(cached) == 0 {
		fmt.Fprintln(e.stdout, "No disks are cached.")
		return exitOK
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
	return exitOK
}

// describeImage is what a cached disk was built from, as far as its note
// says.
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
