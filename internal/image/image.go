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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/hint"
)

// Filesystem is the root filesystem of built disks. Stock bootc images carry
// no install configuration, so one has to be named.
const Filesystem = "xfs"

// Options are what `bootc install` is asked for beyond its defaults. The
// zero value is the default install.
type Options struct {
	Filesystem string
	Bootloader string
	Composefs  bool
	KernelArgs []string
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
	Logf     func(format string, args ...any)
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
			return "", hint.Wrap(fmt.Errorf("auth_file %s is not a file that is there", b.AuthFile),
				"write one with: sudo podman login --authfile %s REGISTRY", b.AuthFile)
		}
	}
	if _, err := b.Run(ctx, "podman", b.pullArgs(image, mustPull)...); err != nil {
		err = fmt.Errorf("pulling %s: %w", image, err)
		if b.AuthFile != "" {
			return "", hint.Wrap(err, "check the image name, and that %s has a login for its registry", b.AuthFile)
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
	if err := os.Rename(disk, base); err != nil {
		return "", err
	}
	return base, nil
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
