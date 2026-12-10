// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/hint"
)

// ImportDir is where imported disk files are kept, each named by its sha256.
const ImportDir = "imports"

// Imported is a disk file taken in by Import.
type Imported struct {
	Digest string
	Size   uint64
	OnDisk uint64
	Added  time.Time
}

var hexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ImportPath is where the import with this digest, "sha256:HEX", is kept.
func ImportPath(cacheDir, digest string) string {
	return filepath.Join(cacheDir, ImportDir, strings.TrimPrefix(digest, "sha256:"))
}

// Import copies the disk file src into the store under its sha256, refusing
// anything but a regular file, and what check refuses of the copy. A digest
// or size that is given must match. A file already there is left as it is.
func Import(cacheDir, src, wantDigest string, wantSize int64, check func(path string) error) (Imported, error) {
	if wantDigest != "" && !hexRe.MatchString(strings.TrimPrefix(wantDigest, "sha256:")) {
		return Imported{}, fmt.Errorf("digest %q: want sha256: and 64 lower-case hex digits", wantDigest)
	}
	// Not followed and not waited on: a link or a pipe in its place is
	// refused, not read.
	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return Imported{}, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return Imported{}, err
	}
	if !info.Mode().IsRegular() {
		return Imported{}, fmt.Errorf("%s: not a regular file", src)
	}
	if wantSize >= 0 && info.Size() != wantSize {
		return Imported{}, fmt.Errorf("%s: %d bytes, not the %d expected", src, info.Size(), wantSize)
	}
	if wantDigest != "" {
		if done, err := Find(cacheDir, wantDigest); err == nil {
			return done, nil
		}
	}

	dir := filepath.Join(cacheDir, ImportDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Imported{}, err
	}
	out, err := os.CreateTemp(dir, ".import-")
	if err != nil {
		return Imported{}, err
	}
	tmp := out.Name()
	defer func() { _ = os.Remove(tmp) }()
	sum, n, err := copyHashed(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Imported{}, err
	}
	digest := "sha256:" + hex.EncodeToString(sum)
	switch {
	case wantSize >= 0 && n != wantSize:
		return Imported{}, fmt.Errorf("%s: read %d bytes, not the %d expected; it changed while it was read", src, n, wantSize)
	case wantDigest != "" && strings.TrimPrefix(wantDigest, "sha256:") != strings.TrimPrefix(digest, "sha256:"):
		return Imported{}, hint.New(fmt.Sprintf("%s is %s, not the %s expected", src, digest, wantDigest), "nothing was imported")
	}
	// Checked as copied, so the file cannot be changed between the check
	// and its use.
	if err := check(tmp); err != nil {
		return Imported{}, err
	}
	if done, err := Find(cacheDir, digest); err == nil {
		return done, nil
	}
	dst := ImportPath(cacheDir, digest)
	if err := os.Rename(tmp, dst); err != nil {
		return Imported{}, err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return Find(cacheDir, digest)
}

// copyHashed copies in to out whole, leaving holes where in reads as zeros,
// and returns its sha256 and length.
func copyHashed(out *os.File, in io.Reader) ([]byte, int64, error) {
	h := sha256.New()
	buf := make([]byte, 1<<20)
	zero := make([]byte, len(buf))
	var n int64
	for {
		k, err := io.ReadFull(in, buf)
		if k > 0 {
			h.Write(buf[:k])
			if bytes.Equal(buf[:k], zero[:k]) {
				if _, err := out.Seek(int64(k), io.SeekCurrent); err != nil {
					return nil, 0, err
				}
			} else if _, err := out.Write(buf[:k]); err != nil {
				return nil, 0, err
			}
			n += int64(k)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return nil, 0, err
		}
	}
	return h.Sum(nil), n, out.Truncate(n)
}

// Find is the import with this digest, or an error saying how to make it.
func Find(cacheDir, digest string) (Imported, error) {
	path := ImportPath(cacheDir, digest)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Imported{}, hint.New(fmt.Sprintf("no disk %s has been imported", digest), "import it first: sudo spawnah import FILE")
	}
	if err != nil {
		return Imported{}, err
	}
	if !info.Mode().IsRegular() {
		return Imported{}, fmt.Errorf("%s: not a regular file", path)
	}
	return imported(info), nil
}

func imported(info os.FileInfo) Imported {
	i := Imported{Digest: "sha256:" + info.Name(), Size: uint64(info.Size()), Added: info.ModTime()} //nolint:gosec // a size is never negative
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		i.OnDisk = uint64(st.Blocks) * 512 //nolint:gosec // nor is its block count
	}
	return i
}

// Imports lists the imports, oldest first.
func Imports(cacheDir string) ([]Imported, error) {
	entries, err := os.ReadDir(filepath.Join(cacheDir, ImportDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Imported
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || !hexRe.MatchString(e.Name()) {
			continue
		}
		out = append(out, imported(info))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Added.Before(out[j].Added) })
	return out, nil
}

// RemoveImport removes the import with this digest.
func RemoveImport(cacheDir, digest string) error {
	err := os.Remove(ImportPath(cacheDir, digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
