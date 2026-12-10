// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/hint"
)

// ImportDir is where imported disk files are kept, each named by its sha256
// and the format it was found to be at import, which is never probed again.
const ImportDir = "imports"

// Imported is a disk file taken in by Import.
type Imported struct {
	Digest string
	Format string
	Path   string
	Size   uint64
	OnDisk uint64
	Added  time.Time
}

var (
	hexRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	storedRe  = regexp.MustCompile(`^([0-9a-f]{64})\.(raw|qcow2)$`)
	formats   = []string{"raw", "qcow2"}
	qcowMagic = []byte("QFI\xfb")
)

func digestHex(digest string) (string, error) {
	h := strings.TrimPrefix(digest, "sha256:")
	if !hexRe.MatchString(h) {
		return "", fmt.Errorf("digest %q: want sha256: and 64 lower-case hex digits", digest)
	}
	return h, nil
}

// otherFormats are the start of disk formats qemu reads that spawnah does
// not, by offset. A file that starts as one of them is refused, never handed
// to qemu to guess at: some name other files that qemu would open.
var otherFormats = []struct {
	at          int
	magic, name string
}{
	{0, "KDMV", "vmdk"},
	{0, "# Disk DescriptorFile", "vmdk"},
	{0, "conectix", "vhd"},
	{0, "vhdxfile", "vhdx"},
	{0, "QED\x00", "qed"},
	{0, "LUKS\xba\xbe", "luks"},
	{0x40, "\x7f\x10\xda\xbe", "vdi"},
	{0, "WithoutFreeSpace", "parallels"},
	{0, "WithouFreSpacExt", "parallels"},
	{0, "Bochs Virtual HD Image", "bochs"},
	{0, "#!/bin/sh\n#V2.0 Format\nmodprobe cloop", "cloop"},
}

// qcowKnown are the qcow2 incompatible features qemu reads within the file
// itself: dirty, corrupt, compression type and extended L2 entries. Bit 2,
// an external data file, and any newer one are refused.
const qcowKnown = 1<<0 | 1<<1 | 1<<3 | 1<<4

// HeaderFormat reads a disk's first bytes: qcow2 if they say so, else raw. A
// qcow2 that reads another file, is encrypted or has a feature not known, and
// a file that starts as another format, are refused.
func HeaderFormat(r io.ReaderAt) (string, error) {
	h := make([]byte, 512)
	n, err := r.ReadAt(h, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	h = h[:n]
	for _, o := range otherFormats {
		if len(h) >= o.at+len(o.magic) && string(h[o.at:o.at+len(o.magic)]) == o.magic {
			return "", fmt.Errorf("a %s disk; spawnah takes raw and qcow2", o.name)
		}
	}
	if n < 4 || !bytes.Equal(h[:4], qcowMagic) {
		return "raw", nil
	}
	if n < 72 {
		return "", errors.New("a qcow2 header too short to read")
	}
	version := binary.BigEndian.Uint32(h[4:8])
	switch {
	case binary.BigEndian.Uint64(h[8:16]) != 0:
		return "", hint.New("the qcow2 reads a backing file", "flatten it into a file of its own first: qemu-img convert -O qcow2 IN.qcow2 FLAT.qcow2")
	case binary.BigEndian.Uint32(h[32:36]) != 0:
		return "", errors.New("the qcow2 is encrypted; decrypt it first")
	case version < 3:
	case n < 80:
		return "", errors.New("a qcow2 header too short to read")
	case binary.BigEndian.Uint64(h[72:80])&(1<<2) != 0:
		return "", errors.New("the qcow2 keeps its data in another file; flatten it first")
	case binary.BigEndian.Uint64(h[72:80])&^qcowKnown != 0:
		return "", fmt.Errorf("the qcow2 uses features spawnah does not know (%#x)", binary.BigEndian.Uint64(h[72:80])&^qcowKnown)
	}
	return "qcow2", nil
}

// Import copies the disk file src into the store under its sha256. The path
// may pass through no symbolic link, and must name a regular file with no
// other hard link. check is given the copy and the format its header shows. A
// digest or size that is given must match. A file already there is left.
func Import(cacheDir, src, wantDigest string, wantSize int64, check func(path, format string) error) (Imported, error) {
	in, info, err := openImport(unix.AT_FDCWD, src, 0)
	if err != nil {
		return Imported{}, err
	}
	defer in.Close()
	return ImportFile(cacheDir, in, info, src, wantDigest, wantSize, check)
}

// ImportFile is Import of a file OpenBeneath opened, src naming it.
func ImportFile(cacheDir string, in *os.File, info os.FileInfo, src, wantDigest string, wantSize int64, check func(path, format string) error) (Imported, error) {
	if wantDigest != "" {
		if _, err := digestHex(wantDigest); err != nil {
			return Imported{}, err
		}
	}
	if wantSize >= 0 && info.Size() != wantSize {
		return Imported{}, fmt.Errorf("%s: %d bytes, not the %d expected", src, info.Size(), wantSize)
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
	// No further than the size checked: a file that grows is refused below,
	// not copied whole.
	sum, n, err := copyHashed(out, io.LimitReader(in, info.Size()+1))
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
	case n != info.Size() || (wantSize >= 0 && n != wantSize):
		return Imported{}, fmt.Errorf("%s: read %d bytes, not %d; it changed while it was read", src, n, info.Size())
	case wantDigest != "" && strings.TrimPrefix(wantDigest, "sha256:") != strings.TrimPrefix(digest, "sha256:"):
		return Imported{}, hint.New(fmt.Sprintf("%s is %s, not the %s expected", src, digest, wantDigest), "nothing was imported")
	}
	if done, err := Find(cacheDir, digest); err == nil {
		return done, nil
	}
	// Checked as copied, so the file cannot change between the check and its
	// use.
	f, err := os.Open(tmp) //nolint:gosec // the store's own copy
	if err != nil {
		return Imported{}, err
	}
	format, err := HeaderFormat(f)
	_ = f.Close()
	if err != nil {
		return Imported{}, fmt.Errorf("%s: %w", src, err)
	}
	if err := check(tmp, format); err != nil {
		return Imported{}, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, strings.TrimPrefix(digest, "sha256:")+"."+format)); err != nil {
		return Imported{}, err
	}
	if d, err := os.Open(dir); err == nil { //nolint:gosec // the store
		_ = d.Sync()
		_ = d.Close()
	}
	return Find(cacheDir, digest)
}

// openImport opens src for reading without following a link anywhere in its
// path, and without opening anything but a regular file with one name: a
// device would act on being opened, and a second name could be a hard link
// to a file only root may read.
func openImport(dirfd int, src string, resolve uint64) (*os.File, os.FileInfo, error) {
	fd, err := unix.Openat2(dirfd, src, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | resolve,
	})
	if errors.Is(err, unix.ELOOP) {
		return nil, nil, fmt.Errorf("%s: the path passes through a symbolic link", src)
	}
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: src, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, nil, err
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return nil, nil, fmt.Errorf("%s: not a regular file", src)
	case st.Nlink != 1:
		return nil, nil, fmt.Errorf("%s: has %d hard links; import a file with one name", src, st.Nlink)
	}
	f, err := os.OpenFile("/proc/self/fd/"+strconv.Itoa(fd), os.O_RDONLY|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	// Non-blocking only so that nothing could wait in the open itself.
	if err := unix.SetNonblock(int(f.Fd()), false); err != nil { //nolint:gosec // a descriptor fits an int
		_ = f.Close()
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if now, ok := info.Sys().(*syscall.Stat_t); !ok || now.Dev != st.Dev || now.Ino != st.Ino || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s: changed while it was opened", src)
	}
	return f, info, nil
}

// OpenBeneath opens name, a path beneath dir, as Import opens a file: dir's
// own path may pass through no link either, and name may not leave it.
func OpenBeneath(dir, name string) (*os.File, os.FileInfo, error) {
	dirfd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer func() { _ = unix.Close(dirfd) }()
	f, info, err := openImport(dirfd, name, unix.RESOLVE_BENEATH)
	if errors.Is(err, unix.EXDEV) {
		return nil, nil, fmt.Errorf("%s: not beneath the import directory", name)
	}
	return f, info, err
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
	h, err := digestHex(digest)
	if err != nil {
		return Imported{}, err
	}
	for _, format := range formats {
		path := filepath.Join(cacheDir, ImportDir, h+"."+format)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Imported{}, err
		}
		if !info.Mode().IsRegular() {
			return Imported{}, fmt.Errorf("%s: not a regular file", path)
		}
		return imported(path, info), nil
	}
	return Imported{}, hint.New(fmt.Sprintf("no disk sha256:%s has been imported", h), "import it first: sudo spawnah import FILE")
}

func imported(path string, info os.FileInfo) Imported {
	m := storedRe.FindStringSubmatch(info.Name())
	i := Imported{Digest: "sha256:" + m[1], Format: m[2], Path: path,
		Size: uint64(info.Size()), Added: info.ModTime()} //nolint:gosec // a size is never negative
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		i.OnDisk = uint64(st.Blocks) * 512 //nolint:gosec // nor is its block count
	}
	return i
}

// Imports lists the imports, oldest first.
func Imports(cacheDir string) ([]Imported, error) {
	dir := filepath.Join(cacheDir, ImportDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Imported
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || !storedRe.MatchString(e.Name()) {
			continue
		}
		out = append(out, imported(filepath.Join(dir, e.Name()), info))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Added.Before(out[j].Added) })
	return out, nil
}

// RemoveImport removes the import with this digest.
func RemoveImport(cacheDir, digest string) error {
	i, err := Find(cacheDir, digest)
	if err != nil {
		return err
	}
	return os.Remove(i.Path)
}
