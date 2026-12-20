// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/image"
)

func TestVMPrepare(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	f.env.tmpDir = f.dir
	dir := filepath.Join(f.env.dataRoot, "var/lib/vmspawn/lab-web")
	disk := filepath.Join(dir, "disk.raw")
	data := filepath.Join(f.env.dataRoot, "var/lib/storage/spawnah-lab-web.volume")

	var calls []string
	var fail string
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		calls = append(calls, line)
		if fail != "" && strings.Contains(line, fail) {
			return nil, errors.New("cut off")
		}
		switch {
		case strings.HasPrefix(line, "podman image inspect"):
			return []byte("sha256:" + strings.Repeat("a", 64)), nil
		case strings.HasPrefix(line, "systemd-creds decrypt"):
			return []byte("{}"), nil
		case strings.HasPrefix(line, "qemu-img info"):
			return []byte(`{"format":"raw"}`), nil
		case strings.HasPrefix(line, "qemu-img convert"):
			return nil, os.WriteFile(args[len(args)-1], []byte("copied"), 0o600)
		}
		return nil, nil
	}
	prepare := func(args ...string) (int, string) {
		calls = nil
		f.out.Reset()
		code := run(f.env, append([]string{"internal", "vm-prepare", "--api", "1", "--dir", "/var/lib/vmspawn/lab-web"}, args...))
		return code, f.out.String()
	}
	img := []string{"--image", "quay.io/fedora/fedora-bootc:45", "--size", "1048576", "--install", `{"filesystem":"ext4"}`, "--auth-file", "/etc/lab/auth.cred"}
	withData := append(slices.Clone(img), "--data", "/var/lib/storage/spawnah-lab-web.volume", "--data-size", "4096")

	// A build that fails, then one whose process was killed.
	fail = "podman run"
	if code, out := prepare(img...); code != exitError {
		t.Fatalf("a failed build: code %d\n%s", code, out)
	}
	if _, err := os.Lstat(disk); err == nil {
		t.Fatal("a failed build left a disk")
	}
	fail = ""
	build := filepath.Join(f.env.cacheDir, ".build-1")
	for _, d := range []string{build, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(disk+".tmp", []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := prepare(withData...); code != exitOK {
		t.Fatalf("code %d\n%s", code, out)
	}
	if info, err := os.Stat(disk); err != nil || info.Size() != 1048576 {
		t.Errorf("the disk: %v, %v", info, err)
	}
	if info, err := os.Stat(data); err != nil || info.Size() != 4096 || info.Mode().Perm() != 0o600 {
		t.Errorf("the data disk: %v, %v", info, err)
	}
	for _, p := range []string{build, disk + ".tmp"} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s is still there", p)
		}
	}
	if !slices.ContainsFunc(calls, func(c string) bool {
		return strings.Contains(c, "podman pull") && strings.Contains(c, "--authfile="+f.dir)
	}) ||
		!slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "podman run") && strings.Contains(c, "ext4") }) {
		t.Errorf("calls: %q", calls)
	}

	// What is there is left as it is, whatever the spec now asks for.
	for _, p := range []string{disk, data} {
		if err := os.WriteFile(p, []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := prepare(withData...); code != exitOK || len(calls) != 0 {
		t.Errorf("a second run: code %d, %q\n%s", code, calls, out)
	}
	for _, p := range []string{disk, data} {
		if got, _ := os.ReadFile(p); string(got) != "mine" {
			t.Errorf("%s was changed: %q", p, got)
		}
	}

	// A data disk that went is not made again: it may only not be mounted.
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if code, out := prepare(withData...); code != exitError || !strings.Contains(out, "the VM had one") || !strings.Contains(out, "hint: ") {
		t.Errorf("a data disk that is gone: code %d\n%s", code, out)
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("made an empty data disk in its place")
	}

	// A link to a disk that is not mounted is a disk too.
	if err := os.Remove(disk); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.dir, "gone"), disk); err != nil {
		t.Fatal(err)
	}
	if code, out := prepare(img...); code != exitOK || len(calls) != 0 {
		t.Errorf("a link: code %d, %q\n%s", code, calls, out)
	}
	_ = os.Remove(disk)

	from := filepath.Join(f.dir, "old.raw")
	if err := os.WriteFile(from, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := prepare("--disk-from", from, "--size", "8192"); code != exitOK {
		t.Errorf("--disk-from: code %d\n%s", code, out)
	}
	if info, err := os.Stat(disk); err != nil || info.Size() != 8192 {
		t.Errorf("the copied disk: %v, %v", info, err)
	}
	if code, out := prepare("--no-disk"); code != exitOK {
		t.Errorf("--no-disk: code %d\n%s", code, out)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "root")); err != nil || len(entries) != 0 {
		t.Errorf("the UKI's root: %v, %v", entries, err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "want one of"},
		{[]string{"--no-disk", "--image", "a", "--size", "1"}, "want one of"},
		{[]string{"--image", "a"}, "needs --size"},
		{[]string{"--no-disk", "--data", "/a"}, "go together"},
		{[]string{"--no-disk", "--data", "a", "--data-size", "1"}, "go together"},
		{[]string{"--no-disk", "--api", "2"}, "this spawnah knows 1"},
		{[]string{"--image", "a", "--size", "1", "--install", `{"new":1}`}, "unknown field"},
		{[]string{"--no-disk", "--new"}, "not defined"},
	} {
		if code, out := prepare(tc.args...); code != exitError || !strings.Contains(out, tc.want) {
			t.Errorf("%v: code %d\n%s", tc.args, code, out)
		}
	}
}

func TestVMPrepareWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".prepare")
	unlock, err := waitLock(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitLock(ctx, path); !errors.Is(err, context.Canceled) {
		t.Errorf("a held lock: %v", err)
	}
	unlock()
	if unlock, err = waitLock(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := image.List(filepath.Dir(path)); err != nil {
		t.Error(err)
	}
}
