// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// TreeDir is where, under the cache, containers' images are kept unpacked:
// one directory per image digest, holding the image's files in "rootfs" and
// what it was unpacked from in "image.json".
const TreeDir = "trees"

// Tree is one unpacked image.
type Tree struct {
	// Name is what a container's unit records of the tree it runs from.
	Name   string               `json:"-"`
	Image  string               `json:"image"`
	Digest string               `json:"digest"`
	Config resource.ImageConfig `json:"config"`
	Built  time.Time            `json:"-"`
	// OnDisk is the space its files take.
	OnDisk uint64 `json:"-"`
}

// Root is the directory a container runs from.
func (t Tree) Root(cacheDir string) string {
	return filepath.Join(cacheDir, TreeDir, t.Name, "rootfs")
}

// treeName is the name of the tree of the image with that digest.
func treeName(digest string) string {
	sum := sha256.Sum256([]byte("tree\n" + digest))
	return hex.EncodeToString(sum[:])[:32]
}

// Tree pulls image and returns its tree, unpacking it if it is not
// unpacked already. mustPull is as for Base.
func (b *Builder) Tree(ctx context.Context, image string, mustPull bool) (Tree, error) {
	// The image is used by its ID from here on: the tag could be moved by
	// someone else between one podman command and the next.
	digest, id, err := b.pull(ctx, image, mustPull, "{{.Digest}} {{.Id}}")
	if err != nil {
		return Tree{}, err
	}
	t := Tree{Name: treeName(digest), Image: image, Digest: digest}
	dir := filepath.Join(b.CacheDir, TreeDir, t.Name)
	if found, ok := readTree(dir); ok {
		found.Name = t.Name
		b.Logf("using unpacked %s", digest)
		return found, nil
	}

	out, err := b.Run(ctx, "podman", "image", "inspect", "--format", "{{json .Config}}", "--", id)
	if err != nil {
		return Tree{}, fmt.Errorf("inspecting %s: %w", image, err)
	}
	if err := json.Unmarshal(out, &t.Config); err != nil {
		return Tree{}, fmt.Errorf("inspecting %s: %w", image, err)
	}

	// Unpacked in a directory of its own and moved into place, so a failed
	// or interrupted unpack never leaves a tree that looks complete.
	if err := os.MkdirAll(filepath.Join(b.CacheDir, TreeDir), 0o700); err != nil {
		return Tree{}, err
	}
	work, err := os.MkdirTemp(filepath.Join(b.CacheDir, TreeDir), ".unpack-")
	if err != nil {
		return Tree{}, err
	}
	defer os.RemoveAll(work)
	b.Logf("unpacking %s", image)
	if err := b.unpack(ctx, image, id, work); err != nil {
		return Tree{}, err
	}
	note, err := json.Marshal(t)
	if err != nil {
		return Tree{}, err
	}
	if err := os.WriteFile(filepath.Join(work, "image.json"), note, 0o600); err != nil {
		return Tree{}, err
	}
	// On disk before it is in place: a tree that a crash had left with half
	// its files would be run as it is.
	if err := syncDir(work); err != nil {
		return Tree{}, err
	}
	// What is in the way is no tree: one whose note cannot be read, or whose
	// removal was cut short. It is no container's either, since a tree is
	// only removed under the cache's exclusive lock and `up` holds it shared.
	if _, err := os.Lstat(dir); err == nil {
		if err := os.RemoveAll(dir); err != nil {
			return Tree{}, err
		}
	}
	// The tree's own directory is root's alone, as MkdirTemp made it and as
	// the cache is; its files keep the modes the image gives them.
	if err := os.Rename(work, dir); err != nil {
		// Another `up` unpacking the same image got there first.
		if found, ok := readTree(dir); ok {
			found.Name = t.Name
			return found, nil
		}
		return Tree{}, err
	}
	return t, nil
}

// readTree reads the tree in dir, if there is a whole one there.
func readTree(dir string) (Tree, bool) {
	note, err := os.ReadFile(filepath.Join(dir, "image.json"))
	if err != nil {
		return Tree{}, false
	}
	var t Tree
	if json.Unmarshal(note, &t) != nil || t.Digest == "" {
		return Tree{}, false
	}
	return t, true
}

// syncDir writes everything of the filesystem dir is on to disk.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd())) //nolint:gosec // a descriptor fits an int
}

// unpack writes the files of image to work/rootfs, by way of a container
// that is never started: podman exports its files as one archive, with the
// owners, modes and extended attributes, file capabilities among them, that
// the image gives them.
//
// The container is given a program, which it never runs, since podman
// refuses to create one from an image that names none, and no volumes.
func (b *Builder) unpack(ctx context.Context, image, imageID, work string) error {
	out, err := b.Run(ctx, "podman", "create", "--quiet", "--image-volume=ignore", "--entrypoint=/spawnah-never-run", "--", imageID)
	if err != nil {
		return fmt.Errorf("unpacking %s: %w", image, err)
	}
	id := strings.TrimSpace(string(out))
	defer func() {
		// Its own context: the container is removed even after a cancel.
		_, _ = b.Run(context.WithoutCancel(ctx), "podman", "rm", "--force", "--volumes", "--", id)
	}()
	archive := filepath.Join(work, "image.tar")
	if _, err := b.Run(ctx, "podman", "export", "--output", archive, "--", id); err != nil {
		return fmt.Errorf("unpacking %s: %w", image, err)
	}
	rootfs := filepath.Join(work, "rootfs")
	// The container's /: every user in it must be able to look in it.
	if err := os.Mkdir(rootfs, 0o755); err != nil { //nolint:gosec // see above
		return err
	}
	if _, err := b.Run(ctx, "tar", "--extract", "--file", archive, "--directory", rootfs,
		"--numeric-owner", "--same-permissions", "--same-owner", "--xattrs", "--xattrs-include=*"); err != nil {
		return fmt.Errorf("unpacking %s: %w", image, err)
	}
	return os.Remove(archive)
}

// pull pulls image and returns the digest of what podman then has for it,
// and with format "{{.Digest}} {{.Id}}" its ID too.
func (b *Builder) pull(ctx context.Context, image string, mustPull bool, format string) (digest, id string, err error) {
	if IsLocal(image) {
		b.Logf("using %s, as built on this host", image)
	} else {
		b.Logf("pulling %s", image)
	}
	// One built on this host is not pulled: there is no registry behind
	// localhost/ to ask, and podman would try one there.
	local := IsLocal(image)
	if !local && b.AuthFile != "" {
		if info, err := os.Stat(b.AuthFile); err != nil || !info.Mode().IsRegular() {
			return "", "", hintAuthFile(b.authName())
		}
	}
	if !local {
		if _, err := b.Run(ctx, "podman", b.pullArgs(image, mustPull)...); err != nil {
			return "", "", b.pullFailed(image, err)
		}
	}
	out, err := b.Run(ctx, "podman", "image", "inspect", "--format", format, "--", image)
	if err != nil && local && ctx.Err() == nil {
		return "", "", NotBuilt(image, err)
	}
	if err != nil {
		return "", "", fmt.Errorf("inspecting %s: %w", image, err)
	}
	digest, id, _ = strings.Cut(strings.TrimSpace(string(out)), " ")
	if !strings.HasPrefix(digest, "sha256:") || format != "{{.Digest}}" && id == "" {
		return "", "", fmt.Errorf("inspecting %s: unexpected answer %q", image, out)
	}
	return digest, id, nil
}

// IsLocal is whether image is one built on this host, which podman keeps
// under localhost/.
func IsLocal(image string) bool { return strings.HasPrefix(image, "localhost/") }

// NotBuilt is the error for a localhost/ image root's podman does not have.
func NotBuilt(image string, err error) error {
	return hint.Wrap(fmt.Errorf("%s is not on this host: %w", image, err),
		"build it as root, which keeps its own images: sudo podman build -t %s .", image)
}

// LocalDigest is the digest of an image built on this host, as root's
// podman has it now: a new one each time it is built again.
func LocalDigest(ctx context.Context, run Runner, image string) (string, error) {
	out, err := run(ctx, "podman", "image", "inspect", "--format", "{{.Digest}}", "--", image)
	if err != nil && ctx.Err() != nil {
		return "", err
	}
	if err != nil {
		return "", NotBuilt(image, err)
	}
	digest := strings.TrimSpace(string(out))
	if !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("inspecting %s: unexpected answer %q", image, out)
	}
	return digest, nil
}

// Trees returns the unpacked images, oldest first. Only directories with a
// tree's name and its note are trees: anything else is left alone.
func Trees(cacheDir string) ([]Tree, error) {
	entries, err := os.ReadDir(filepath.Join(cacheDir, TreeDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Tree
	for _, e := range entries {
		if !e.IsDir() || !nameRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(cacheDir, TreeDir, e.Name())
		note, err := os.ReadFile(filepath.Join(dir, "image.json"))
		if err != nil {
			continue
		}
		t := Tree{}
		_ = json.Unmarshal(note, &t) // a note that cannot be read is no note
		t.Name = e.Name()
		if info, err := os.Stat(filepath.Join(dir, "image.json")); err == nil {
			t.Built = info.ModTime()
		}
		t.OnDisk = usage(filepath.Join(dir, "rootfs"))
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Built.Equal(out[j].Built) {
			return out[i].Built.Before(out[j].Built)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// usage is the space the files under dir take, each hard link once.
func usage(dir string) uint64 {
	var n uint64
	seen := map[[2]uint64]bool{}
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // what cannot be read is not counted
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // nor what has gone since
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			key := [2]uint64{st.Dev, st.Ino} //nolint:unconvert // Dev is not uint64 everywhere
			if !seen[key] {
				seen[key] = true
				n += uint64(st.Blocks) * 512 //nolint:gosec // a block count is not negative
			}
		}
		return nil
	})
	return n
}

// RemoveTree deletes an unpacked image. Its note goes first, so that one cut
// short is no longer taken for a tree, and is cleared by Leftovers.
func RemoveTree(cacheDir, name string) error {
	dir := filepath.Join(cacheDir, TreeDir, name)
	if err := os.Remove(filepath.Join(dir, "image.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.RemoveAll(dir)
}

// treeLeftovers removes what unpacks that were killed left, and trees whose
// removal was cut short.
func treeLeftovers(cacheDir string) (int, error) {
	entries, err := os.ReadDir(filepath.Join(cacheDir, TreeDir))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		dir := filepath.Join(cacheDir, TreeDir, e.Name())
		switch {
		case strings.HasPrefix(e.Name(), ".unpack-"):
		case nameRe.MatchString(e.Name()) && e.IsDir():
			if _, err := os.Lstat(filepath.Join(dir, "image.json")); !errors.Is(err, os.ErrNotExist) {
				continue
			}
		default:
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
