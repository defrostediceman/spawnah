// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestImport(t *testing.T) {
	cache, src := t.TempDir(), filepath.Join(t.TempDir(), "disk.raw")
	// 4 MiB, the middle two of them zeros, which stay a hole.
	data := make([]byte, 4<<20)
	copy(data, "boot sector")
	copy(data[3<<20:], "the end")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	ok := func(string) error { return nil }

	got, err := Import(cache, src, "", -1, ok)
	if err != nil || got.Digest != digest || got.Size != uint64(len(data)) {
		t.Fatalf("import: %+v, %v", got, err)
	}
	stored := ImportPath(cache, digest)
	if back, err := os.ReadFile(stored); err != nil || string(back) != string(data) {
		t.Fatalf("stored copy differs: %v", err)
	}
	if info, err := os.Stat(stored); err != nil || info.Mode().Perm() != 0o600 || got.OnDisk == 0 || got.OnDisk >= uint64(len(data)) {
		t.Errorf("stored: %v, %v, %d on disk", info.Mode(), err, got.OnDisk)
	}
	// Again, and with what it is said to be: nothing new.
	again, err := Import(cache, src, digest, int64(len(data)), func(string) error { return errors.New("not checked again") })
	if err != nil || again.Digest != digest {
		t.Errorf("again: %+v, %v", again, err)
	}
	if list, err := Imports(cache); err != nil || len(list) != 1 || list[0].Digest != digest {
		t.Errorf("list: %+v, %v", list, err)
	}

	other := "sha256:" + strings.Repeat("0", 64)
	for name, call := range map[string]func() error{
		"wrong digest": func() error { _, err := Import(t.TempDir(), src, other, -1, ok); return err },
		"wrong size":   func() error { _, err := Import(t.TempDir(), src, "", 5, ok); return err },
		"bad digest":   func() error { _, err := Import(t.TempDir(), src, "sha256:xyz", -1, ok); return err },
		"refused": func() error {
			_, err := Import(t.TempDir(), src, "", -1, func(string) error { return errors.New("backing file") })
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: imported", name)
		}
	}

	// Neither a link nor a pipe is read.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	for _, p := range []string{link, fifo} {
		if _, err := Import(empty, p, "", -1, ok); err == nil {
			t.Errorf("%s: imported", p)
		}
	}
	if list, _ := Imports(empty); len(list) != 0 {
		t.Errorf("refused imports left %+v", list)
	}

	if _, err := Find(cache, other); err == nil {
		t.Error("found what was never imported")
	}
	if err := os.WriteFile(filepath.Join(cache, ImportDir, ".import-123"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := Leftovers(cache); err != nil || n != 1 {
		t.Errorf("leftovers: %d, %v", n, err)
	}
	if err := RemoveImport(cache, digest); err != nil {
		t.Fatal(err)
	}
	if list, _ := Imports(cache); len(list) != 0 {
		t.Errorf("after remove: %+v", list)
	}
}
