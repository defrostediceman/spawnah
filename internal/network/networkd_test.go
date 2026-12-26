// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// udevdDir is a directory as udevd has while it runs.
func udevdDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := errors.Join(os.WriteFile(filepath.Join(dir, "control"), nil, 0o600), os.Mkdir(filepath.Join(dir, "data"), 0o700)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestNetworkdLeaveAlone(t *testing.T) {
	was := syscall.Umask(0o077)
	defer syscall.Umask(was)
	n := Networkd{Dir: udevdDir(t), State: t.TempDir()}
	var ran []string
	var fails error
	n.Udevadm = func(_ context.Context, args ...string) error {
		ran = append(ran, strings.Join(args, " "))
		return fails
	}
	// After systemd's 80-net-setup-link.rules, which has networkd manage vt-*.
	path := filepath.Join(n.Dir, "rules.d", "81-spawnah-lab.rules")
	const read = "control --reload"
	step := func(what, want string, links ...string) {
		t.Helper()
		ran = nil
		err := n.LeaveAlone(t.Context(), "lab", func() ([]string, error) {
			// Asked before it has the lock, it could put back an older list.
			f, err := os.Open(filepath.Join(n.State, ".networkd-lab.lock"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Errorf("%s: asked for the links without the lock: %v", what, err)
			}
			return links, nil
		})
		if want != "" && !errors.Is(err, fails) || want == "" && err != nil || strings.Join(ran, "; ") != want {
			t.Errorf("%s: %v, ran %q, want %q", what, err, ran, want)
		}
		content, err := os.ReadFile(path)
		if len(links) == 0 {
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %v\n%s", what, err, content)
			}
			return
		}
		rules := ""
		for _, l := range links {
			rules += `SUBSYSTEM=="net", KERNEL=="` + l + `", ENV{ID_NET_MANAGED_BY}="spawnah"` + "\n"
		}
		if _, got, _ := strings.Cut(string(content), "\n"); err != nil || got != rules {
			t.Errorf("%s: %v\n%s", what, err, content)
		}
	}
	step("none", "")
	step("made", read, "sp-a", "vt-a")
	for p, want := range map[string]os.FileMode{filepath.Dir(path): 0o755, path: 0o644} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, info.Mode(), err, want)
		}
	}
	step("the same", "", "sp-a", "vt-a")
	step("one more", read, "sp-a", "vt-a", "vt-b")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	step("removed by hand", read, "sp-a", "vt-a", "vt-b")
	// udevd looks for new rules by itself too, a few seconds later.
	fails = errors.New("no")
	step("udevd does not answer", read, "sp-a")
	step("the same again", "", "sp-a")
	step("gone", "")
	step("still gone", "")

	// With no udevd nobody is told, and nothing is made that looks like one.
	n.Dir = filepath.Join(t.TempDir(), "udev")
	err := errors.Join(n.LeaveAlone(t.Context(), "lab", func() ([]string, error) { return []string{"vt-a"}, nil }), n.LookAgain(t.Context(), []string{"lo"}))
	if _, there := os.Stat(n.Dir); err != nil || there == nil || len(ran) != 0 {
		t.Errorf("no udevd: %v, %v, ran %q", err, there, ran)
	}
}

// Of guests that start together one tells udevd for them all, and none is
// held up for long when it does not answer.
func TestNetworkdTogether(t *testing.T) {
	var reloads atomic.Int32
	n := Networkd{Dir: udevdDir(t), State: t.TempDir(), Udevadm: func(context.Context, ...string) error { reloads.Add(1); return nil }}
	together := func(links []string) (took time.Duration, failed int32) {
		var wg sync.WaitGroup
		var bad atomic.Int32
		start := time.Now()
		for range 10 {
			wg.Go(func() {
				if n.LeaveAlone(t.Context(), "lab", func() ([]string, error) { return links, nil }) != nil {
					bad.Add(1)
				}
			})
		}
		wg.Wait()
		return time.Since(start), bad.Load()
	}
	if _, failed := together([]string{"vt-a"}); failed != 0 || reloads.Load() != 1 {
		t.Errorf("%d failed, %d reloads", failed, reloads.Load())
	}
	was := networkdWait
	defer func() { networkdWait = was }()
	networkdWait = 200 * time.Millisecond
	n.Udevadm = func(ctx context.Context, _ ...string) error { <-ctx.Done(); return fmt.Errorf("stuck: %w", ctx.Err()) }
	if took, failed := together([]string{"vt-b"}); failed == 0 || took > 5*time.Second {
		t.Errorf("stuck: %d failed after %s", failed, took)
	}
}

// udevd looks once more at links it looked at before it had the rules, and at
// no other.
func TestNetworkdLookAgain(t *testing.T) {
	var ran [][]string
	n := Networkd{Dir: udevdDir(t), Udevadm: func(_ context.Context, args ...string) error { ran = append(ran, args); return nil }}
	again := [][]string{{"trigger", "--settle", "--subsystem-match=net", "--sysname-match=lo"}}
	for _, tt := range []struct {
		name, entry string
		want        [][]string
	}{
		{"of nobody's", "", again},
		{"networkd's", "I:1\nE:ID_NET_MANAGED_BY=io.systemd.Network\nG:systemd\n", again},
		{"spawnah's", "I:1\nE:ID_NET_MANAGED_BY=spawnah\nG:systemd\n", nil},
	} {
		if err := os.WriteFile(filepath.Join(n.Dir, "data", "n1"), []byte(tt.entry), 0o600); err != nil {
			t.Fatal(err)
		}
		ran = nil
		// The second is not there.
		if err := n.LookAgain(t.Context(), []string{"lo", "sp-none"}); err != nil || !slices.EqualFunc(ran, tt.want, slices.Equal) {
			t.Errorf("%s: %v, ran %q, want %q", tt.name, err, ran, tt.want)
		}
	}
}
