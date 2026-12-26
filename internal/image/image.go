// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package image builds VM base disks from bootc images, caches them and clones
// them for each VM.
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

// Filesystem is the root filesystem of built disks.
const Filesystem = "xfs"

// Options are what `bootc install` is asked for beyond its defaults.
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

// pullArgs passes --authfile, since root's podman does not look where a user's
// login wrote. Without mustPull the policy is "newer", so an image never pushed
// and an offline `up` work; with it, the host's copy cannot stand in for the
// image the plan saw.
func (b *Builder) pullArgs(image string, mustPull bool) []string {
	return PullArgs(image, b.AuthFile, mustPull)
}

// PullArgs is the podman command that pulls an image.
func PullArgs(image, authFile string, mustPull bool) []string {
	args := []string{"pull", "--quiet"}
	if !mustPull {
		args = append(args, "--policy=newer")
	}
	if authFile != "" {
		args = append(args, "--authfile="+authFile)
	}
	return append(args, "--", image)
}

// Base pulls image and returns the path of its base disk at size bytes,
// building the disk if it is not cached. The guest upgrades itself along the
// name its disk was installed with, so a cached disk serves that name alone.
func (b *Builder) Base(ctx context.Context, image string, size uint64, opts Options, mustPull bool) (string, error) {
	digest, id, err := b.pull(ctx, image, mustPull, "{{.Digest}} {{.Id}}")
	if err != nil {
		return "", err
	}

	base := filepath.Join(b.CacheDir, cacheKey(image, digest, size, opts)+".raw")
	// One filed before the name was part of the key is its note's name's. With
	// no note there is no telling, and it is not used.
	old := filepath.Join(b.CacheDir, cacheKey("", digest, size, opts)+".raw")
	if _, err := os.Stat(old); err == nil && noteOf(old).Image == image {
		base = old
	}
	if _, err := os.Stat(base); err == nil {
		// A disk whose note has gone gets it again.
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
	// The image is installed by its ID, so the disk holds the digest it is
	// filed under even if the name moves meanwhile.
	if _, err := b.Run(ctx, "podman", InstallArgs(image, id, work, "", opts)...); err != nil {
		return "", fmt.Errorf("bootc install of %s: %w", image, err)
	}
	// What the disk was built from goes beside it first, so a listing can
	// say what each disk is.
	if err := writeNote(base, image, digest, opts); err != nil {
		return "", err
	}
	if err := os.Rename(disk, base); err != nil {
		return "", err
	}
	return base, nil
}

func hintAuthFile(name string) error {
	return hint.Wrap(fmt.Errorf("auth_file %s is not a file that is there", name),
		"write one with: sudo podman login --authfile %s REGISTRY", name)
}

func (b *Builder) pullFailed(image string, err error) error {
	err = fmt.Errorf("pulling %s: %w", image, err)
	if b.AuthFile != "" {
		return hint.Wrap(err, "check the image name, and that %s has a login for its registry", b.authName())
	}
	return hint.Wrap(err, "check the image name, and that root can pull it: sudo podman pull %s; "+
		"auth_file in the spec names a login file for a private image", image)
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

// BuiltFrom is the digest of the image the cached disk at path was built
// from, as its note has it; empty if it has no note.
func BuiltFrom(path string) string { return noteOf(path).Digest }

// noteOf is the note of the cached disk at path, empty if it has none that can
// be read.
func noteOf(path string) Cached {
	var c Cached
	if note, err := os.ReadFile(notePath(path)); err != nil || json.Unmarshal(note, &c) != nil { //nolint:gosec // a disk of the cache's
		return Cached{}
	}
	return c
}

func notePath(disk string) string { return strings.TrimSuffix(disk, ".raw") + ".json" }

func writeNote(disk, image, digest string, opts Options) error {
	note, err := json.Marshal(Cached{Image: image, Digest: digest, Options: opts})
	if err != nil {
		return err
	}
	return os.WriteFile(notePath(disk), note, 0o600)
}

var nameRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// List returns the disks in the cache, oldest first.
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

// Lock keeps an `up` and a prune out of each other's way: `up` holds it shared
// so a prune cannot delete a disk about to be copied.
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

// Leftovers removes what killed builds and unpacks left in the cache.
func Leftovers(cacheDir string) (int, error) {
	n, err := treeLeftovers(cacheDir)
	if err != nil {
		return n, err
	}
	work, err := filepath.Glob(filepath.Join(cacheDir, ".build-*"))
	if err != nil {
		return 0, err
	}
	imports, err := filepath.Glob(filepath.Join(cacheDir, ImportDir, ".import-*"))
	if err != nil {
		return 0, err
	}
	work = append(work, imports...)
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

// Remove deletes a cached disk and its note.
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

// cacheKey names a cached disk. With no image it is the key of disks cached
// before the image's name was part of it.
func cacheKey(image, digest string, size uint64, opts Options) string {
	key := fmt.Appendf(nil, "%s\n%d\n%s\n", digest, size, opts.filesystem())
	// Only what differs from the default is added, so disks cached before
	// the options existed are still found.
	if opts.Bootloader != "" || opts.Composefs || len(opts.KernelArgs) > 0 {
		key = fmt.Appendf(key, "%s\n%t\n%q\n", opts.Bootloader, opts.Composefs, opts.KernelArgs)
	}
	if image != "" {
		key = fmt.Appendf(key, "image %q\n", image)
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:32]
}

// InstallArgs is the podman command that installs the image on the disk.raw
// there is in work. The container has a name if one is given. With an id,
// podman runs that and the installed system still follows image for its
// updates; bootc is not asked to fetch image, so an offline install, a
// localhost/ image and a private one install as they do without the id.
func InstallArgs(image, id, work, name string, opts Options) []string {
	args := []string{"run", "--rm"}
	if name != "" {
		args = append(args, "--name", name)
	}
	args = append(args,
		"--privileged", "--pid=host",
		"--security-opt", "label=type:unconfined_t",
		"-v", "/dev:/dev",
		"-v", "/var/lib/containers:/var/lib/containers",
		"-v", work+":/output",
	)
	if id != "" {
		args = append(args, id,
			"bootc", "install", "to-disk", "--target-imgref", image, "--skip-fetch-check")
	} else {
		args = append(args, image, "bootc", "install", "to-disk")
	}
	args = append(args, "--via-loopback", "--generic-image",
		"--filesystem", opts.filesystem(), "--wipe")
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

// Clone copies the base disk to dst, which must not exist; dst appears only
// once whole and synced.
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
// VM's disk. The old TPM state and variables go first, so a change cut short is
// redone.
func TakeNext(dir string) (bool, error) {
	next := filepath.Join(dir, "disk.next")
	if _, err := os.Lstat(next); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	// The variables are kept under several names: see the unit.
	gone, err := filepath.Glob(filepath.Join(dir, "efi-vars*"))
	if err != nil {
		return false, err
	}
	for _, path := range append(gone, filepath.Join(dir, "tpm")) {
		if err := os.RemoveAll(path); err != nil {
			return false, err
		}
	}
	return true, os.Rename(next, filepath.Join(dir, "disk.raw"))
}
