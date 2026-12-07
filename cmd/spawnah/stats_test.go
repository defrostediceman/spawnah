// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What each VM and container that is up uses, from systemd and its control
// group, as podman stats shows it.
func TestStats(t *testing.T) {
	f := newFixture(t)
	f.writeSpec("project = \"lab\"\n[vm.db]\nimage = \"y\"\nmemory = \"2G\"\n[vm.idle]\nimage = \"y\"\n")
	f.install()
	unit := "[Service]\nExecStart=/bin/true\n\n[X-Spawnah]\nProject=lab\nKind=ct\nName=web\nHash=x\nBase=t1\nSpec={}\n"
	if err := os.WriteFile(filepath.Join(f.env.unitDir, "spawnah-lab-ct-web.service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	f.writeSpec("project = \"lab\"\n[vm.db]\nimage = \"y\"\nmemory = \"2G\"\nlabels = { tier = \"db\" }\n[vm.idle]\nimage = \"y\"\n[container.web]\nimage = \"x\"\n")
	f.env.systemd.(*fakeState).stopped = map[string]bool{"spawnah-lab-vm-idle.service": true}
	f.env.proc = t.TempDir()
	f.env.cgroup = t.TempDir()
	f.env.statsEvery = 10 * time.Millisecond
	if err := os.WriteFile(filepath.Join(f.env.proc, "meminfo"), []byte("MemTotal:       16000000 kB\nMemFree: 1 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	group := func(unit, iostat string) {
		dir := filepath.Join(f.env.cgroup, "system.slice", unit)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "io.stat"), []byte(iostat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	group("spawnah-lab-vm-db.service", "259:0 rbytes=1500000 wbytes=2000 rios=1 wios=1 dbytes=0 dios=0\n8:0 rbytes=500000 wbytes=0\n")
	group("spawnah-lab-ct-web.service", "")

	// Each sample has used half a processor more on db, and none on web.
	var shows []string
	var onShow func(n int)
	cpu := int64(0)
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" || args[0] != "show" {
			return nil, fmt.Errorf("unexpected %s %v", name, args)
		}
		shows = append(shows, strings.Join(args[2:], " "))
		if onShow != nil {
			onShow(len(shows))
		}
		cpu += int64(f.env.statsEvery / 2)
		var out []string
		for _, u := range args[2:] {
			switch u {
			case "spawnah-lab-vm-db.service":
				out = append(out, fmt.Sprintf("Id=%s\nControlGroup=/system.slice/%s\nCPUUsageNSec=%d\nMemoryCurrent=1000000000\nMemoryMax=infinity\nTasksCurrent=9\n", u, u, cpu))
			case "spawnah-lab-vm-idle.service":
				out = append(out, fmt.Sprintf("Id=%s\nControlGroup=/system.slice/%s\nCPUUsageNSec=0\nMemoryCurrent=[not set]\nMemoryMax=infinity\nTasksCurrent=[not set]\n", u, u))
			case "spawnah-lab-ct-web.service":
				out = append(out, fmt.Sprintf("Id=%s\nControlGroup=/system.slice/%s\nCPUUsageNSec=5\nMemoryCurrent=13000000\nMemoryMax=268435456\nTasksCurrent=12\n", u, u))
			default:
				out = append(out, "Id="+u+"\nControlGroup=\nCPUUsageNSec=[not set]\n")
			}
		}
		return []byte(strings.Join(out, "\n")), nil
	}
	stats := func(args ...string) (int, string) {
		f.out.Reset()
		shows = nil
		return run(f.env, append([]string{"stats", "-f", f.specPath}, args...)), f.out.String()
	}

	// Not as root, and only those that are up.
	code, out := stats("--no-stream")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != exitOK || len(lines) != 3 || len(shows) != 2 || strings.Contains(out, "idle") {
		t.Fatalf("code %d, asked %v\n%s", code, shows, out)
	}
	if !strings.HasPrefix(lines[0], "NAME") || !strings.Contains(lines[0], "BLOCK I/O") ||
		!strings.Contains(lines[1], "container.web") || !strings.Contains(lines[1], "13MB / 268MB") || !strings.Contains(lines[1], "4.84%") || !strings.HasSuffix(lines[1], "12") ||
		!strings.Contains(lines[2], "vm.db") || !strings.Contains(lines[2], "1GB / 2.15GB") || !strings.Contains(lines[2], "2MB / 2kB") || !strings.HasSuffix(lines[2], "-") {
		t.Errorf("got:\n%s", out)
	}

	// JSON, and only those named.
	code, out = stats("--json", "db")
	var got struct {
		Project string     `json:"project"`
		Stats   []statsRow `json:"stats"`
	}
	if code != exitOK || json.Unmarshal([]byte(out), &got) != nil || len(got.Stats) != 1 {
		t.Fatalf("json: code %d\n%s", code, out)
	}
	if r := got.Stats[0]; r.Name != "db" || r.Kind != "vm" || r.CPU <= 0 || r.Memory != 1000000000 || r.MemoryLimit != 2<<30 || r.BlockRead != 2000000 || r.PIDs != -1 {
		t.Errorf("json: %+v", r)
	}

	// Refreshed, each over the time between.
	f.env.statsRounds = 3
	if code, out := stats("db"); code != exitOK || strings.Count(out, "NAME") != 3 || len(shows) != 4 {
		t.Errorf("stream: code %d, asked %d times\n%s", code, len(shows), out)
	}

	// One that starts while it runs is shown from the next round on: here
	// as the first round's figures are read, in the goroutine reading them.
	sd := f.env.systemd.(*fakeState)
	f.env.statsRounds = 2
	onShow = func(n int) {
		if n == 2 {
			sd.stopped = nil
		}
	}
	if code, out := stats(); code != exitOK || strings.Count(out, "vm.idle") != 1 || strings.Count(out, "NAME") != 2 {
		t.Errorf("started while streaming: code %d\n%s", code, out)
	}
	onShow = nil

	// Nothing up: an empty list for a program, not null.
	sd.stopped = map[string]bool{"spawnah-lab-vm-idle.service": true, "spawnah-lab-vm-db.service": true, "spawnah-lab-ct-web.service": true}
	if code, out := stats("--json"); code != exitOK || !strings.Contains(out, `"stats": []`) {
		t.Errorf("nothing up: code %d\n%s", code, out)
	}
	sd.stopped = map[string]bool{"spawnah-lab-vm-idle.service": true}

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-l", "tier=db", "db"}, "stats takes names or -l, not both"},
		{[]string{"nope"}, `no VM or container "nope" in the spec`},
		{[]string{"idle"}, "idle is not running"},
	} {
		if code, out := stats(c.args...); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%v: code %d\n%s", c.args, code, out)
		}
	}
}

func TestStatsSize(t *testing.T) {
	for b, want := range map[int64]string{0: "0B", 999: "999B", 1000: "1kB", 13041664: "13MB", 2147483648: "2.15GB", 689000000: "689MB"} {
		if got := statsSize(b); got != want {
			t.Errorf("%d: %s, want %s", b, got, want)
		}
	}
}
