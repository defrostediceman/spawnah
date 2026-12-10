// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func write(t *testing.T, path string, b []byte) string {
	t.Helper()
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// qcow2 is a qcow2 header of version 3 with the fields given set.
func qcow2(backing uint64, crypt uint32, incompat uint64) []byte {
	h := make([]byte, 104)
	copy(h, "QFI\xfb")
	binary.BigEndian.PutUint32(h[4:], 3)
	binary.BigEndian.PutUint64(h[8:], backing)
	binary.BigEndian.PutUint32(h[32:], crypt)
	binary.BigEndian.PutUint64(h[72:], incompat)
	return h
}

func TestImport(t *testing.T) {
	cache, dir := t.TempDir(), t.TempDir()
	// 4 MiB, the middle two of them zeros, which stay a hole.
	data := make([]byte, 4<<20)
	copy(data, "boot sector")
	copy(data[3<<20:], "the end")
	src := write(t, filepath.Join(dir, "disk.raw"), data)
	digest := digestOf(data)
	var checked string
	ok := func(_, format string) error { checked = format; return nil }

	got, err := Import(cache, src, "", -1, ok)
	if err != nil || got.Digest != digest || got.Format != "raw" || checked != "raw" || got.Size != uint64(len(data)) {
		t.Fatalf("import: %+v, %v", got, err)
	}
	if filepath.Base(got.Path) != strings.TrimPrefix(digest, "sha256:")+".raw" {
		t.Errorf("stored as %s", got.Path)
	}
	if back, err := os.ReadFile(got.Path); err != nil || !bytes.Equal(back, data) {
		t.Fatalf("stored copy differs: %v", err)
	}
	if info, err := os.Stat(got.Path); err != nil || info.Mode().Perm() != 0o600 || got.OnDisk == 0 || got.OnDisk >= uint64(len(data)) {
		t.Errorf("stored: %v, %v, %d on disk", info.Mode(), err, got.OnDisk)
	}
	// Again, and with what it is said to be: nothing new, but read all the
	// same, so a digest says nothing of what is stored.
	again, err := Import(cache, src, digest, int64(len(data)), func(string, string) error { return errors.New("not checked again") })
	if err != nil || again.Digest != digest {
		t.Errorf("again: %+v, %v", again, err)
	}
	other := write(t, filepath.Join(dir, "other.raw"), []byte("something else"))
	if _, err := Import(cache, other, digest, -1, ok); err == nil || !strings.Contains(err.Error(), "not the "+digest) {
		t.Errorf("another file given a stored digest: %v", err)
	}

	// qcow2 by its header; one that reads another file, or is encrypted, is
	// refused before the check is asked.
	q := qcow2(0, 0, 0)
	got, err = Import(cache, write(t, filepath.Join(dir, "d.qcow2"), q), "", -1, ok)
	if err != nil || got.Format != "qcow2" || !strings.HasSuffix(got.Path, ".qcow2") {
		t.Errorf("qcow2: %+v, %v", got, err)
	}
	for name, b := range map[string][]byte{
		"backing file":  qcow2(0x200, 0, 0),
		"encrypted":     qcow2(0, 1, 0),
		"external data": qcow2(0, 0, 1<<2),
	} {
		never := func(string, string) error { t.Errorf("%s: checked", name); return nil }
		if _, err := Import(t.TempDir(), write(t, filepath.Join(dir, "bad.qcow2"), b), "", -1, never); err == nil {
			t.Errorf("%s: imported", name)
		}
	}

	if list, err := Imports(cache); err != nil || len(list) != 2 {
		t.Errorf("list: %+v, %v", list, err)
	}
	for name, call := range map[string]func() error{
		"wrong size": func() error { _, err := Import(t.TempDir(), src, "", 5, ok); return err },
		"bad digest": func() error { _, err := Import(t.TempDir(), src, "sha256:xyz", -1, ok); return err },
		"refused": func() error {
			_, err := Import(t.TempDir(), src, "", -1, func(string, string) error { return errors.New("no") })
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: imported", name)
		}
	}

	// No link anywhere in the path, no second name, nothing but a regular
	// file: a device is never opened.
	linkDir := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(dir, linkDir); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard.raw")
	if err := os.Link(src, hard); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	for _, p := range []string{filepath.Join(linkDir, "disk.raw"), link, hard, fifo, "/dev/null", dir} {
		if _, err := Import(empty, p, "", -1, ok); err == nil {
			t.Errorf("%s: imported", p)
		}
	}
	if list, _ := Imports(empty); len(list) != 0 {
		t.Errorf("refused imports left %+v", list)
	}

	for _, d := range []string{"sha256:" + strings.Repeat("0", 64), "sha256:" + strings.Repeat("A", 64), "../x"} {
		if _, err := Find(cache, d); err == nil {
			t.Errorf("%s: found", d)
		}
	}
	write(t, filepath.Join(cache, ImportDir, ".import-123"), nil)
	if n, err := Leftovers(cache); err != nil || n != 1 {
		t.Errorf("leftovers: %d, %v", n, err)
	}
	if err := RemoveImport(cache, digest); err != nil {
		t.Fatal(err)
	}
	if list, _ := Imports(cache); len(list) != 1 {
		t.Errorf("after remove: %+v", list)
	}
}

// The header decides the format, recorded once at import.
func TestHeaderFormat(t *testing.T) {
	dirtyCorrupt := string(qcow2(0, 0, 1<<0|1<<1|1<<3|1<<4))
	for b, want := range map[string]string{"": "raw", "QF": "raw", "boot": "raw", string(qcow2(0, 0, 0)): "qcow2", dirtyCorrupt: "qcow2"} {
		if got, err := HeaderFormat(bytes.NewReader([]byte(b))); err != nil || got != want {
			t.Errorf("%q: %s, %v", b[:min(len(b), 4)], got, err)
		}
	}
	vdi := make([]byte, 512)
	copy(vdi[0x40:], "\x7f\x10\xda\xbe")
	for name, b := range map[string][]byte{
		"vmdk sparse":     []byte("KDMV\x01\x00\x00\x00"),
		"vmdk descriptor": []byte("# Disk DescriptorFile\nRW 8 FLAT \"/dev/sda\" 0\n"),
		"vhd":             []byte("conectix"),
		"vhdx":            []byte("vhdxfile"),
		"qed":             []byte("QED\x00"),
		"luks":            []byte("LUKS\xba\xbe\x00\x01"),
		"vdi":             vdi,
		"unknown feature": qcow2(0, 0, 1<<5),
	} {
		if got, err := HeaderFormat(bytes.NewReader(b)); err == nil {
			t.Errorf("%s: taken as %s", name, got)
		}
	}
}
