// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package image turns a bootc container image into VM disks: one base disk
// per image and size, built once with `bootc install to-disk` and cached,
// then cloned for each VM.
package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// Filesystem is the root filesystem of built disks. Stock bootc images carry
// no install configuration, so one has to be named.
const Filesystem = "xfs"

// Options are what `bootc install` is asked for beyond its defaults. The
// zero value is the default install.
type Options struct {
	Filesystem string   `json:"filesystem,omitempty"`
	Bootloader string   `json:"bootloader,omitempty"`
	Composefs  bool     `json:"composefs,omitempty"`
	KernelArgs []string `json:"kernel_args,omitempty"`
}

func (o Options) filesystem() string {
	if o.Filesystem != "" {
		return o.Filesystem
	}
	return Filesystem
}

// Runner runs a host command and returns its standard output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

type Builder struct {
	Run Runner
	// CacheDir holds the base disks, named by what they were built from.
	CacheDir string
	// AuthFile, if set, is the registry login file podman is pointed at.
	// AuthName is what to call it in a message: the spec's own name for it,
	// where AuthFile is a decrypted copy that will be gone by then.
	AuthFile string
	AuthName string
	Logf     func(format string, args ...any)
}

func (b *Builder) authName() string {
	if b.AuthName != "" {
		return b.AuthName
	}
	return b.AuthFile
}

// pullArgs names the login file, if there is one. Without it podman looks
// where it always does, which for root is not where a user's `podman login`
// wrote.
//
// With mustPull off the policy is podman's "newer": what the registry has is
// fetched if it differs from the copy here, and the copy here is used if the
// pull fails, whatever the reason. So an image built on this host and never
// pushed works, and so does `up` with the network down. It is off only when
// nothing has said what the registry holds: once the plan has seen the
// registry's image, settling for the copy here would rebuild a VM from the
// very image it was being moved off.
func (b *Builder) pullArgs(image string, mustPull bool) []string {
	args := []string{"pull", "--quiet"}
	if !mustPull {
		args = append(args, "--policy=newer")
	}
	if b.AuthFile != "" {
		args = append(args, "--authfile="+b.AuthFile)
	}
	return append(args, "--", image)
}

// Base pulls image and returns the path of its base disk at size bytes,
// building the disk if it is not cached. mustPull says the registry has been
// asked about the image and the pull has to reach it too.
func (b *Builder) Base(ctx context.Context, image string, size uint64, opts Options, mustPull bool) (string, error) {
	b.Logf("pulling %s", image)
	if b.AuthFile != "" {
		if info, err := os.Stat(b.AuthFile); err != nil || !info.Mode().IsRegular() {
			return "", hint.Wrap(fmt.Errorf("auth_file %s is not a file that is there", b.authName()),
				"write one with: sudo podman login --authfile %s REGISTRY", b.authName())
		}
	}
	if _, err := b.Run(ctx, "podman", b.pullArgs(image, mustPull)...); err != nil {
		err = fmt.Errorf("pulling %s: %w", image, err)
		if b.AuthFile != "" {
			return "", hint.Wrap(err, "check the image name, and that %s has a login for its registry", b.authName())
		}
		return "", hint.Wrap(err, "check the image name, and that root can pull it: sudo podman pull %s; "+
			"auth_file in the spec names a login file for a private image", image)
	}
	out, err := b.Run(ctx, "podman", "image", "inspect", "--format", "{{.Digest}}", "--", image)
	if err != nil {
		return "", fmt.Errorf("inspecting %s: %w", image, err)
	}
	digest := strings.TrimSpace(string(out))
	if !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("inspecting %s: unexpected digest %q", image, digest)
	}

	base := filepath.Join(b.CacheDir, cacheKey(digest, size, opts)+".raw")
	if _, err := os.Stat(base); err == nil {
		// A disk from before notes were written gets its note now, while
		// what it was built from is known.
		if _, err := os.Stat(notePath(base)); errors.Is(err, os.ErrNotExist) {
			if err := writeNote(base, image, digest, opts); err != nil {
				return "", err
			}
		}
		b.Logf("using cached disk for %s", digest)
		return base, nil
	}

	// Build in a directory of its own and move the result into place, so a
	// failed or interrupted build never leaves a disk that looks complete.
	if err := os.MkdirAll(b.CacheDir, 0o700); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(b.CacheDir, ".build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)

	disk := filepath.Join(work, "disk.raw")
	if err := createSparse(disk, size); err != nil {
		return "", err
	}
	b.Logf("building a %d MiB disk from %s (this takes a few minutes)", size>>20, image)
	if _, err := b.Run(ctx, "podman", installArgs(image, work, opts)...); err != nil {
		return "", fmt.Errorf("bootc install of %s: %w", image, err)
	}
	// What the disk was built from goes beside it first, so a listing can
	// say what each disk is. A disk with no such note is one from before
	// they were written, and is listed without.
	if err := writeNote(base, image, digest, opts); err != nil {
		return "", err
	}
	if err := os.Rename(disk, base); err != nil {
		return "", err
	}
	return base, nil
}

// Cached is one base disk in the cache.
type Cached struct {
	// Name is what a VM's unit records of the disk it was copied from.
	Name    string  `json:"-"`
	Image   string  `json:"image"`
	Digest  string  `json:"digest"`
	Options Options `json:"options"`
	Size    uint64  `json:"-"`
	// OnDisk is the space the file takes, which for a sparse disk is far
	// less than Size.
	OnDisk uint64    `json:"-"`
	Built  time.Time `json:"-"`
}

// Name is the name of the cached disk at path.
func Name(path string) string { return strings.TrimSuffix(filepath.Base(path), ".raw") }

func notePath(disk string) string { return strings.TrimSuffix(disk, ".raw") + ".json" }

func writeNote(disk, image, digest string, opts Options) error {
	note, err := json.Marshal(Cached{Image: image, Digest: digest, Options: opts})
	if err != nil {
		return err
	}
	return os.WriteFile(notePath(disk), note, 0o600)
}

// Digest is the image the cached disk at path was built from, as its note
// has it; empty if it has no note.
func Digest(path string) string {
	var c Cached
	if note, err := os.ReadFile(notePath(path)); err == nil {
		_ = json.Unmarshal(note, &c)
	}
	return c.Digest
}

// nameRe is what cacheKey makes. Nothing else in the cache directory is a
// cached disk, whatever it is called: a file someone left there is not
// listed, and so never pruned.
var nameRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// List returns the disks in the cache, oldest first. A cache that does not
// exist yet is an empty one.
func List(cacheDir string) ([]Cached, error) {
	paths, err := filepath.Glob(filepath.Join(cacheDir, "*.raw"))
	if err != nil {
		return nil, err
	}
	var out []Cached
	for _, p := range paths {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue // removed since the directory was read
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || !nameRe.MatchString(Name(p)) {
			continue
		}
		c := Cached{}
		if note, err := os.ReadFile(notePath(p)); err == nil {
			_ = json.Unmarshal(note, &c) // a note that cannot be read is no note
		}
		c.Name, c.Built = Name(p), info.ModTime()
		c.Size = uint64(info.Size()) //nolint:gosec // a file's size is not negative
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			c.OnDisk = uint64(st.Blocks) * 512 //nolint:gosec // nor is its block count
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Built.Equal(out[j].Built) {
			return out[i].Built.Before(out[j].Built)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ErrBusy is Lock's answer when the cache is in use the other way.
var ErrBusy = errors.New("the disk cache is in use")

// Lock keeps an `up` and a prune out of each other's way. An `up` holds it
// shared from before it asks for a base disk until the unit that records the
// disk is written; without it a prune in between would remove a disk that is
// about to be copied, or was just built for a VM that is down waiting for
// it. A prune asks for it alone and does not wait.
func Lock(cacheDir string, exclusive bool) (unlock func(), err error) {
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(cacheDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX | syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil { //nolint:gosec // a descriptor fits an int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// Leftovers removes what builds that were killed left in the cache: their
// work directories, each of which can hold a whole disk, and notes whose
// disk never arrived. Call it holding the cache alone, when no build can be
// running. It returns how many things it removed.
func Leftovers(cacheDir string) (int, error) {
	n := 0
	work, err := filepath.Glob(filepath.Join(cacheDir, ".build-*"))
	if err != nil {
		return 0, err
	}
	for _, w := range work {
		if err := os.RemoveAll(w); err != nil {
			return n, err
		}
		n++
	}
	notes, err := filepath.Glob(filepath.Join(cacheDir, "*.json"))
	if err != nil {
		return n, err
	}
	for _, note := range notes {
		name := strings.TrimSuffix(filepath.Base(note), ".json")
		if !nameRe.MatchString(name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(cacheDir, name+".raw")); errors.Is(err, os.ErrNotExist) {
			if err := os.Remove(note); err != nil && !errors.Is(err, os.ErrNotExist) {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// Remove deletes a cached disk and its note. A VM made from it is not
// touched: it has a copy of its own.
func Remove(cacheDir, name string) error {
	disk := filepath.Join(cacheDir, name+".raw")
	if err := os.Remove(disk); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(notePath(disk)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func cacheKey(digest string, size uint64, opts Options) string {
	key := fmt.Appendf(nil, "%s\n%d\n%s\n", digest, size, opts.filesystem())
	// Only what differs from the default is added, so disks cached before
	// the options existed are still found.
	if opts.Bootloader != "" || opts.Composefs || len(opts.KernelArgs) > 0 {
		key = fmt.Appendf(key, "%s\n%t\n%q\n", opts.Bootloader, opts.Composefs, opts.KernelArgs)
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:32]
}

// installArgs is the podman command that installs image onto the disk file
// in work. bootc needs the host's devices and container storage to do it.
func installArgs(image, work string, opts Options) []string {
	args := []string{
		"run", "--rm", "--privileged", "--pid=host",
		"--security-opt", "label=type:unconfined_t",
		"-v", "/dev:/dev",
		"-v", "/var/lib/containers:/var/lib/containers",
		"-v", work + ":/output",
		image,
		"bootc", "install", "to-disk", "--via-loopback", "--generic-image",
		"--filesystem", opts.filesystem(), "--wipe",
	}
	if opts.Bootloader != "" {
		args = append(args, "--bootloader", opts.Bootloader)
	}
	if opts.Composefs {
		args = append(args, "--composefs-backend")
	}
	for _, arg := range opts.KernelArgs {
		args = append(args, "--karg="+arg)
	}
	return append(args, "/output/disk.raw")
}

func createSparse(path string, size uint64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if size > 1<<62 {
		return fmt.Errorf("disk size %d is too large", size)
	}
	return f.Truncate(int64(size))
}

// Clone copies the base disk to dst, which must not exist. On a filesystem
// with reflinks the copy shares the base's blocks and is instant; otherwise
// the data is copied and holes are kept as holes. dst appears only once the
// copy is complete and on disk, so an interrupted clone never leaves a disk
// that looks whole.
func Clone(base, dst string) (err error) {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%s: %w", dst, os.ErrExist)
	}
	in, err := os.Open(base)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, dst)
		}
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()

	if unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) != nil {
		if err := copySparse(out, in); err != nil {
			return err
		}
	}
	return out.Sync()
}

// copySparse copies only the regions of in that hold data.
func copySparse(out, in *os.File) error {
	info, err := in.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if err := out.Truncate(size); err != nil {
		return err
	}
	fd := int(in.Fd())
	var off int64
	for off < size {
		data, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break // only a hole is left
		}
		if err != nil {
			return err
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		if _, err := in.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := out.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(out, in, hole-data); err != nil {
			return err
		}
		off = hole
	}
	return nil
}

// TakeNext makes the disk waiting in a VM's directory, if there is one, the
// VM's disk, and reports whether it did. The TPM's state and the firmware's
// variables go with the old disk, as at any replace: keys sealed for the old
// installation mean nothing to the new one. They go first, so that a change
// that is cut short is done again at the next call and not left half done.
func TakeNext(dir string) (bool, error) {
	next := filepath.Join(dir, "disk.next")
	if _, err := os.Lstat(next); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	for _, name := range []string{"tpm", "efi-vars", "efi-vars-secure-boot"} {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return false, err
		}
	}
	return true, os.Rename(next, filepath.Join(dir, "disk.raw"))
}
