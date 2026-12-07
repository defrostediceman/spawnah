// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// statsRow is what one VM or container is using. With --json it is printed
// as it is; the names are part of spawnah's interface.
type statsRow struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// CPU is the processor time it used over the time measured, as a
	// percentage of one processor: two busy ones are 200.
	CPU float64 `json:"cpu_percent"`
	// Memory is what its unit has in use on the host, in bytes: for a VM,
	// the guest memory it has touched and the emulator's own.
	Memory int64 `json:"memory_bytes"`
	// MemoryLimit is the most it may have: its memory setting, or for a
	// container with none, the host's.
	MemoryLimit int64 `json:"memory_limit_bytes"`
	// BlockRead and BlockWrite are what it has read and written to disks
	// since it started: for a VM, its guest's disk traffic.
	BlockRead  int64 `json:"block_read_bytes"`
	BlockWrite int64 `json:"block_write_bytes"`
	// PIDs is how many processes and threads a container has; -1 for a VM,
	// whose are its guest's.
	PIDs int64 `json:"pids"`
}

// statsSample is what systemd and the control group say of a unit at once.
type statsSample struct {
	at                time.Time
	cpuNS             int64
	memory, memoryMax int64
	tasks             int64
	read, write       int64
}

// cmdStats shows what the VMs and containers that are up, or those named,
// are using, as podman stats does: refreshed until interrupted, or once.
func cmdStats(ctx context.Context, e env, cfg *config.Config, names []string, stream bool) error {
	if len(names) > 0 && len(e.selector) > 0 {
		return hint.New("stats takes names or -l, not both", "name the VMs and containers, or pick them out by label")
	}
	existing, err := discover(ctx, e, cfg.Project)
	if err != nil {
		return quiet(ctx, err)
	}
	var named []host.Existing
	for _, name := range names {
		kind, _, ok := specKind(cfg, name)
		if !ok {
			vms := strings.Join(vmNames(cfg), ", ")
			if vms == "" {
				vms = "none"
			}
			return hint.New(fmt.Sprintf("no VM or container %q in the spec", name), "the spec's containers are: %s; its VMs: %s", containerNames(cfg), vms)
		}
		i := slices.IndexFunc(existing, func(x host.Existing) bool { return x.Kind == kind && x.Name == name })
		if i < 0 || !existing[i].Active {
			return hint.New(fmt.Sprintf("%s is not running", name), "start it with: spawnah start %s", name)
		}
		if !slices.ContainsFunc(named, func(x host.Existing) bool { return x.Kind == kind && x.Name == name }) {
			named = append(named, existing[i])
		}
	}
	// Without names, those that are up as each round begins: one started
	// since is shown from the next.
	pick := func() ([]host.Existing, error) {
		if len(names) > 0 {
			return named, nil
		}
		if existing == nil {
			var err error
			if existing, err = discover(ctx, e, cfg.Project); err != nil {
				return nil, err
			}
		}
		var out []host.Existing
		for _, x := range existing {
			if x.Kind != resource.KindNetwork && x.Active && e.picked(cfg, x.Kind, x.Name) {
				out = append(out, x)
			}
		}
		existing = nil
		return out, nil
	}
	hostMemory := e.hostMemory()

	picked, err := pick()
	if err != nil {
		return quiet(ctx, err)
	}
	before, err := e.statsSamples(ctx, picked)
	if err != nil {
		return quiet(ctx, err)
	}
	every := e.statsEvery
	if every == 0 {
		every = 2 * time.Second
	}
	clear := stream && !e.json && e.stdoutTerminal
	for round := 1; ; round++ {
		// The first is over a second, to show something soon; the rest
		// over the time between.
		wait := every
		if round == 1 {
			wait = min(every, time.Second)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		after, err := e.statsSamples(ctx, picked)
		if err != nil {
			return quiet(ctx, err)
		}
		rows := []statsRow{}
		for _, x := range picked {
			a, ok := after[x.UnitName()]
			if !ok {
				continue // stopped since
			}
			row := statsRow{Name: x.Name, Kind: kindWord(x.ID()), Memory: a.memory, BlockRead: a.read, BlockWrite: a.write, PIDs: a.tasks}
			if b, ok := before[x.UnitName()]; ok && a.at.After(b.at) && a.cpuNS >= b.cpuNS {
				row.CPU = float64(a.cpuNS-b.cpuNS) / float64(a.at.Sub(b.at).Nanoseconds()) * 100
			}
			row.MemoryLimit = a.memoryMax
			if x.Kind == resource.KindVM {
				row.PIDs = -1
				if v, ok := cfg.VMs[x.Name]; ok && row.MemoryLimit <= 0 {
					row.MemoryLimit = int64(v.Memory) //nolint:gosec // a VM's memory, checked by the spec
				}
			}
			if row.MemoryLimit <= 0 {
				row.MemoryLimit = hostMemory
			}
			rows = append(rows, row)
		}
		if e.json {
			return writeJSON(e.stdout, struct {
				Project string     `json:"project"`
				Stats   []statsRow `json:"stats"`
			}{cfg.Project, rows})
		}
		if clear {
			fmt.Fprint(e.stdout, "\x1b[H\x1b[2J")
		} else if round > 1 {
			fmt.Fprintln(e.stdout)
		}
		if err := writeStats(e.stdout, rows); err != nil {
			return err
		}
		if !stream || (e.statsRounds > 0 && round >= e.statsRounds) {
			return nil
		}
		// Those up now, with what they had used by the end of this round:
		// one new to the list is measured from there.
		now, err := pick()
		if err != nil {
			return quiet(ctx, err)
		}
		before = after
		if !slices.EqualFunc(now, picked, func(a, b host.Existing) bool { return a.UnitName() == b.UnitName() }) {
			if before, err = e.statsSamples(ctx, now); err != nil {
				return quiet(ctx, err)
			}
		}
		picked = now
	}
}

// quiet is err, or nothing once interrupted: Ctrl-C ends stats, whatever
// it was doing then.
func quiet(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func writeStats(out io.Writer, rows []statsRow) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tCPU %\tMEM USAGE / LIMIT\tMEM %\tBLOCK I/O\tPIDS")
	for _, r := range rows {
		pct := "-"
		if r.MemoryLimit > 0 {
			pct = fmt.Sprintf("%.2f%%", float64(r.Memory)/float64(r.MemoryLimit)*100)
		}
		pids := "-"
		if r.PIDs >= 0 {
			pids = strconv.FormatInt(r.PIDs, 10)
		}
		fmt.Fprintf(w, "%s.%s\t%.2f%%\t%s / %s\t%s\t%s / %s\t%s\n", r.Kind, r.Name, r.CPU,
			statsSize(r.Memory), statsSize(r.MemoryLimit), pct, statsSize(r.BlockRead), statsSize(r.BlockWrite), pids)
	}
	return w.Flush()
}

// statsSize is a size as podman stats shows one: 0B, 812kB, 1.25GB.
func statsSize(b int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB"}
	f, i := float64(b), 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%dB", b)
	}
	return fmt.Sprintf("%.3g%s", f, units[i])
}

// statsSamples asks systemd once for every unit's figures, and reads what
// it does not keep from the units' control groups. A unit that is not
// running has none.
func (e env) statsSamples(ctx context.Context, xs []host.Existing) (map[string]statsSample, error) {
	out := map[string]statsSample{}
	if len(xs) == 0 {
		return out, nil
	}
	args := []string{"show", "--property=Id,ControlGroup,CPUUsageNSec,MemoryCurrent,MemoryMax,TasksCurrent"}
	for _, x := range xs {
		args = append(args, x.UnitName())
	}
	now := time.Now()
	text, err := e.run(ctx, "systemctl", args...)
	if err != nil {
		return nil, err
	}
	for _, block := range strings.Split(strings.TrimSpace(string(text)), "\n\n") {
		props := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				props[k] = v
			}
		}
		cg := props["ControlGroup"]
		if props["Id"] == "" || cg == "" || filepath.Clean(cg) != cg || !strings.HasPrefix(cg, "/") {
			continue
		}
		s := statsSample{at: now, cpuNS: number(props["CPUUsageNSec"]), memory: number(props["MemoryCurrent"]),
			memoryMax: number(props["MemoryMax"]), tasks: number(props["TasksCurrent"])}
		s.read, s.write = ioStat(filepath.Join(e.cgroup, cg, "io.stat"))
		out[props["Id"]] = s
	}
	return out, nil
}

// number is systemd's figure, or 0 for one it has not, as "[not set]" or
// "infinity".
func number(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ioStat totals the bytes read and written on every device in a control
// group's io.stat; nothing if it has none.
func ioStat(path string) (read, write int64) {
	f, err := os.Open(path) //nolint:gosec // a unit's control group
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		for _, field := range strings.Fields(sc.Text()) {
			if v, ok := strings.CutPrefix(field, "rbytes="); ok {
				read += number(v)
			} else if v, ok := strings.CutPrefix(field, "wbytes="); ok {
				write += number(v)
			}
		}
	}
	return read, write
}

// hostMemory is the host's memory in bytes, from /proc/meminfo; 0 if it
// cannot be read.
func (e env) hostMemory() int64 {
	data, err := os.ReadFile(filepath.Join(e.proc, "meminfo"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			f := strings.Fields(v)
			if len(f) == 2 && f[1] == "kB" {
				return number(f[0]) * 1024
			}
		}
	}
	return 0
}
