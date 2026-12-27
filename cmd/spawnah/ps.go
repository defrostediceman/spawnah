// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const (
	psUsage  = "usage: spawnah ps [-f FILE] [--json] [VM|CONTAINER]"
	topUsage = "usage: spawnah top [-f FILE] [--json] VM|CONTAINER, flags before the name; spawnah ps lists them"
)

// userHZ is the unit of the times in /proc/PID/stat: always 100 on Linux.
const userHZ = 100

type psRow struct {
	PID int `json:"pid"`
	// UID is the user it runs as in the container, -1 for one the container
	// has no number for.
	UID     int64    `json:"uid"`
	CPU     float64  `json:"cpu_seconds"`
	RSS     int64    `json:"rss_bytes"`
	Command []string `json:"command"`
}

// cmdPs lists what is up, or the processes in one container, read from the
// host's /proc.
func cmdPs(ctx context.Context, e env, cfg *config.Config, name string) error {
	if name == "" {
		e.running = true
		_, err := cmdStatus(ctx, e, cfg)
		return err
	}
	if _, ok := cfg.VMs[name]; ok {
		// A VM's are its guest's: its own ps says what they are.
		if e.json {
			return hint.New("ps --json is for a container's processes", "run it without --json, or: spawnah exec %s ps", name)
		}
		code, err := e.execVM(ctx, cfg, name, []string{"ps", "-ww", "-eo", "pid,user,time,rss,args"}, execOpts{mode: console.Auto})
		if err == nil && code != 0 {
			err = fmt.Errorf("ps in %s ended with status %d", name, code)
		}
		return err
	}
	if _, ok := cfg.Containers[name]; !ok {
		return hint.New(fmt.Sprintf("no VM or container %q in the spec", name), "the spec's containers are: %s; its VMs: %s",
			containerNames(cfg), strings.Join(vmNames(cfg), ", "))
	}
	leader, err := e.containerLeader(ctx, cfg.Project, name)
	if err != nil {
		return err
	}
	// The whole unit cgroup: root in the container can move its init into a
	// group of its own.
	path, ok := e.unitCgroup(leader, cfg.Project, name)
	if !ok {
		return containerNotRunning(cfg.Project, name)
	}
	unitName := "/" + resource.UnitName(cfg.Project, resource.KindContainer, name)
	if i := strings.Index(path+"/", unitName+"/"); i >= 0 {
		path = path[:i+len(unitName)]
	}
	levels := len(nsPIDs(e.proc, leader))
	// Every process's user is numbered as the init's user namespace numbers
	// it: one in a namespace of its own inside has a map of its own.
	uidMap, _ := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(leader), "uid_map")) //nolint:gosec // a number
	var rows []psRow
	err = filepath.WalkDir(filepath.Join(e.cgroup, path), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return nil //nolint:nilerr // a group that has gone since is no matter
		}
		procs, err := os.ReadFile(p) //nolint:gosec // a path under the container's control group
		if err != nil {
			return nil //nolint:nilerr // and neither is one going
		}
		for _, f := range strings.Fields(string(procs)) {
			n, err := strconv.Atoi(f)
			if err != nil || n <= 0 {
				continue
			}
			// In the group but outside the container's PID namespace, such as
			// nsenter or nspawn: not the container's.
			if row, ok := e.psRow(n, levels, uidMap); ok && e.underCgroup(n, path) {
				rows = append(rows, row)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return containerNotRunning(cfg.Project, name)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].PID < rows[j].PID })
	if e.json {
		return writeJSON(e.stdout, struct {
			Project   string  `json:"project"`
			Container string  `json:"container"`
			Processes []psRow `json:"processes"`
		}{cfg.Project, name, rows})
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "PID\tUSER\tTIME\tRSS\tCOMMAND")
	for _, r := range rows {
		user := "?"
		switch {
		case r.UID == 0:
			user = "root"
		case r.UID > 0:
			user = strconv.FormatInt(r.UID, 10)
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", r.PID, user, cpuTime(r.CPU), memSize(r.RSS), printable(strings.Join(r.Command, " ")))
	}
	return w.Flush()
}

func (e env) underCgroup(pid int, path string) bool {
	cgroup, err := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(pid), "cgroup")) //nolint:gosec // a number
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(cgroup), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok && p == filepath.Clean(p) && (p == path || strings.HasPrefix(p, path+"/")) {
			return true
		}
	}
	return false
}

// psRow reads process pid from /proc if it is at least levels deep in PID
// namespaces, numbered as the container sees it.
func (e env) psRow(n, levels int, uidMap []byte) (psRow, bool) {
	pid := strconv.Itoa(n)
	status, err := os.ReadFile(filepath.Join(e.proc, pid, "status"))
	if err != nil {
		return psRow{}, false
	}
	var row psRow
	var comm string
	var nspid []string
	hostUID := int64(-1)
	sc := bufio.NewScanner(strings.NewReader(string(status)))
	for sc.Scan() {
		key, value, _ := strings.Cut(sc.Text(), ":")
		fields := strings.Fields(value)
		switch {
		case key == "Name":
			comm = strings.TrimSpace(value)
		case key == "NSpid":
			nspid = fields
		case key == "Uid" && len(fields) > 1:
			hostUID, _ = strconv.ParseInt(fields[1], 10, 64)
		case key == "VmRSS" && len(fields) > 0:
			kb, _ := strconv.ParseInt(fields[0], 10, 64)
			row.RSS = kb * 1024
		}
	}
	if levels == 0 || len(nspid) < levels {
		return psRow{}, false
	}
	if row.PID, err = strconv.Atoi(nspid[levels-1]); err != nil {
		return psRow{}, false
	}
	row.UID = innerUID(uidMap, hostUID)
	// utime and stime, after the name, which may itself hold a ")".
	if stat, err := os.ReadFile(filepath.Join(e.proc, pid, "stat")); err == nil {
		if i := strings.LastIndexByte(string(stat), ')'); i >= 0 {
			if f := strings.Fields(string(stat[i+1:])); len(f) > 12 {
				u, _ := strconv.ParseInt(f[11], 10, 64)
				s, _ := strconv.ParseInt(f[12], 10, 64)
				row.CPU = float64(u+s) / userHZ
			}
		}
	}
	cmdline, _ := os.ReadFile(filepath.Join(e.proc, pid, "cmdline"))
	if args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00"); args[0] != "" {
		row.Command = args
	} else {
		row.Command = []string{"[" + comm + "]"}
	}
	return row, true
}

func innerUID(m []byte, uid int64) int64 {
	if uid < 0 {
		return -1
	}
	for _, line := range strings.Split(string(m), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		inside, err1 := strconv.ParseInt(f[0], 10, 64)
		outside, err2 := strconv.ParseInt(f[1], 10, 64)
		count, err3 := strconv.ParseInt(f[2], 10, 64)
		if err1 == nil && err2 == nil && err3 == nil && uid >= outside && uid-outside < count {
			return inside + uid - outside
		}
	}
	return -1
}

func nsPIDs(proc string, pid int) []string {
	status, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "status")) //nolint:gosec // a number
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(status), "\n") {
		if v, ok := strings.CutPrefix(line, "NSpid:"); ok {
			return strings.Fields(v)
		}
	}
	return nil
}

// printable replaces non-printable characters with "?": a command line is the
// container's to set.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

func cpuTime(seconds float64) string {
	s := int64(seconds)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func memSize(b int64) string {
	switch {
	case b == 0:
		return "-"
	case b >= 1<<30:
		return fmt.Sprintf("%.1fG", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%dK", b>>10)
}
