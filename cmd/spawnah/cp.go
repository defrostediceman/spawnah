// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
)

const cpUsage = "usage: spawnah cp [-f FILE] CONTAINER:PATH HOSTPATH, or HOSTPATH CONTAINER:PATH"

// cpEnd is one side of a copy: a path under a root, the host's or a
// running container's.
type cpEnd struct {
	root *os.Root
	// path is relative to root, cleaned: "." for the root itself.
	path string
	// dir is whether it was written with a trailing slash, as a directory.
	dir bool
	// owner is who what is made here belongs to; -1 to leave it.
	owner int
}

// cmdCp copies a file or a directory between the host and a running
// container, either way, as podman cp does.
//
// The container's side is reached through its init's root on the host, and
// every path there is resolved inside that root, symbolic links too: what
// the container has made of its files cannot send a copy anywhere else on
// the host. What is copied in belongs to root in the container.
func cmdCp(ctx context.Context, e env, cfg *config.Config, from, to string) error {
	srcName, srcPath, srcIn := cpSplit(cfg, from)
	dstName, dstPath, dstIn := cpSplit(cfg, to)
	switch {
	case srcIn && dstIn:
		return hint.New("cp copies between the host and a container, not between two", "copy to the host first, then on")
	case !srcIn && !dstIn:
		return hint.New("cp needs a container's path on one side, as NAME:PATH", cpUsage)
	}
	name := srcName
	if dstIn {
		name = dstName
	}
	if _, ok := cfg.VMs[name]; ok {
		return hint.New(fmt.Sprintf("cp into or out of VM %s is not supported yet", name), "for now: spawnah exec %s with a pipe, such as: spawnah exec -i %s sh -c 'cat > /path' < file", name, name)
	}

	ct, err := e.containerRoot(ctx, cfg.Project, name)
	if err != nil {
		return err
	}
	defer ct.root.Close()
	host, err := os.OpenRoot("/")
	if err != nil {
		return err
	}
	defer host.Close()

	src, dst := cpEnd{root: host, owner: -1}, cpEnd{root: host, owner: -1}
	if srcIn {
		src.root = ct.root
		src.path, src.dir = cpPath(srcPath, "/")
	} else {
		src.path, src.dir = cpPath(from, cwd())
	}
	if dstIn {
		dst.root, dst.owner = ct.root, ct.owner
		dst.path, dst.dir = cpPath(dstPath, "/")
	} else {
		dst.path, dst.dir = cpPath(to, cwd())
	}
	// The container's links are followed as they are in it: an absolute
	// one from its root, as /etc/localtime's.
	for _, end := range []*cpEnd{&src, &dst} {
		if end.root == ct.root {
			p, err := inRoot(end.root, end.path)
			if err != nil {
				return err
			}
			end.path = p
		}
	}
	return cpCopy(src, dst)
}

// cpSplit reads NAME:PATH, where NAME is one of the spec's VMs or
// containers. A path that starts with / or . is the host's, whatever it
// holds.
func cpSplit(cfg *config.Config, s string) (string, string, bool) {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") {
		return "", "", false
	}
	name, p, ok := strings.Cut(s, ":")
	if !ok {
		return "", "", false
	}
	if _, _, ok := specKind(cfg, name); !ok {
		return "", "", false
	}
	return name, p, true
}

// cpPath is p as a path under a root, relative to dir if it is relative,
// and whether it ends in a slash.
func cpPath(p, dir string) (string, bool) {
	trailing := strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/.")
	if !path.IsAbs(p) {
		p = path.Join(dir, p)
	}
	rel := strings.TrimPrefix(path.Clean(p), "/")
	if rel == "" {
		rel = "."
	}
	return rel, trailing
}

func cwd() string {
	d, err := os.Getwd()
	if err != nil {
		return "/"
	}
	return d
}

// inRoot is p with every link on the way to it followed as it would be
// with root as /: an absolute link starts again from root, and .. goes no
// higher than it. What is not there yet is left as it is. What it gives has
// no links left in it, but they can change before it is used: root's own
// checks still refuse a path that would leave it.
func inRoot(root *os.Root, p string) (string, error) {
	var done []string
	rest := strings.Split(p, "/")
	for links := 0; len(rest) > 0; {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(done) > 0 {
				done = done[:len(done)-1]
			}
			continue
		}
		next := path.Join(append(done, c)...)
		fi, err := root.Lstat(next)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			// Not there, or not a link: taken as it is, and what follows
			// is not there either.
			done = append(done, c)
			if err != nil {
				done = append(done, rest...)
				rest = nil
			}
			continue
		}
		if links++; links > 40 {
			return "", fmt.Errorf("/%s: too many levels of symbolic links", p)
		}
		target, err := root.Readlink(next)
		if err != nil {
			return "", cpErr(next, err)
		}
		if strings.HasPrefix(target, "/") {
			done = nil
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	if len(done) == 0 {
		return ".", nil
	}
	return path.Clean(path.Join(done...)), nil
}

// containerRoot opens a running container's root, as its init sees it, and
// finds who root in it is on the host.
func (e env) containerRoot(ctx context.Context, project, name string) (cpEnd, error) {
	leader, err := e.containerLeader(ctx, project, name)
	if err != nil {
		return cpEnd{}, err
	}
	root, err := os.OpenRoot(filepath.Join(e.proc, strconv.Itoa(leader), "root"))
	if err != nil {
		return cpEnd{}, fmt.Errorf("opening %s's root: %w", name, err)
	}
	// Opened, it is that process's for good: whether the process is still
	// the container's init is asked after, so a number that passed to
	// another process since is not taken for it.
	uidMap, err := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(leader), "uid_map")) //nolint:gosec // a number
	if _, ok := e.unitCgroup(leader, project, name); !ok || err != nil {
		_ = root.Close()
		return cpEnd{}, containerNotRunning(project, name)
	}
	owner := int(innerToHost(uidMap, 0))
	return cpEnd{root: root, owner: owner}, nil
}

// innerToHost is the host's number for user uid of a user namespace with
// this map; uid itself when it maps none, as for the host's own.
func innerToHost(m []byte, uid int64) int64 {
	for _, line := range strings.Split(string(m), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		inner, err1 := strconv.ParseInt(f[0], 10, 64)
		outer, err2 := strconv.ParseInt(f[1], 10, 64)
		count, err3 := strconv.ParseInt(f[2], 10, 64)
		if err1 == nil && err2 == nil && err3 == nil && uid >= inner && uid < inner+count {
			return outer + uid - inner
		}
	}
	return uid
}

// cpCopy copies src to dst as cp -r would: into dst if that is a directory,
// as dst if it is not there yet.
func cpCopy(src, dst cpEnd) error {
	// The source itself is followed if it is a link, as podman's is.
	fi, err := src.root.Stat(src.path)
	if err != nil {
		return cpErr(src.path, err)
	}
	if src.dir && !fi.IsDir() {
		return fmt.Errorf("/%s is not a directory", src.path)
	}
	target := dst.path
	switch dfi, err := dst.root.Stat(dst.path); {
	case err == nil && dfi.IsDir():
		if src.path != "." {
			target = path.Join(dst.path, path.Base(src.path))
		} else if !fi.IsDir() {
			return fmt.Errorf("/ is not a file")
		}
	case err == nil && fi.IsDir():
		return fmt.Errorf("cannot copy directory /%s onto file /%s", src.path, dst.path)
	case err == nil:
		// A file onto a file: replaced.
	case errors.Is(err, fs.ErrNotExist):
		if dst.dir {
			return fmt.Errorf("/%s: no such directory", dst.path)
		}
		pfi, perr := dst.root.Stat(path.Dir(dst.path))
		if perr != nil || !pfi.IsDir() {
			return fmt.Errorf("/%s: no such directory", path.Dir(dst.path))
		}
	default:
		return cpErr(dst.path, err)
	}
	return cpEntry(src, src.path, fi, dst, target)
}

// cpEntry copies one file, directory or link, and what a directory holds.
func cpEntry(src cpEnd, sp string, fi fs.FileInfo, dst cpEnd, dp string) error {
	mode := fi.Mode()
	switch {
	case mode.IsDir():
		if err := dst.root.Mkdir(dp, mode.Perm()|0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return cpErr(dp, err)
		}
		if err := cpOwn(dst, dp, false); err != nil {
			return err
		}
		d, err := src.root.Open(sp)
		if err != nil {
			return cpErr(sp, err)
		}
		entries, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return cpErr(sp, err)
		}
		for _, ent := range entries {
			cfi, err := src.root.Lstat(path.Join(sp, ent.Name()))
			if err != nil {
				return cpErr(path.Join(sp, ent.Name()), err)
			}
			if err := cpEntry(src, path.Join(sp, ent.Name()), cfi, dst, path.Join(dp, ent.Name())); err != nil {
				return err
			}
		}
		return dst.root.Chmod(dp, mode.Perm())
	case mode&fs.ModeSymlink != 0:
		link, err := src.root.Readlink(sp)
		if err != nil {
			return cpErr(sp, err)
		}
		if err := dst.root.Remove(dp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return cpErr(dp, err)
		}
		if err := dst.root.Symlink(link, dp); err != nil {
			return cpErr(dp, err)
		}
		return cpOwn(dst, dp, true)
	case mode.IsRegular():
		in, err := src.root.Open(sp)
		if err != nil {
			return cpErr(sp, err)
		}
		defer in.Close()
		out, err := dst.root.OpenFile(dp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
		if err != nil {
			return cpErr(dp, err)
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return cpErr(dp, err)
		}
		// Its own mode, whatever the umask made of it.
		if err := out.Chmod(mode.Perm()); err != nil {
			_ = out.Close()
			return cpErr(dp, err)
		}
		if err := out.Close(); err != nil {
			return cpErr(dp, err)
		}
		return cpOwn(dst, dp, false)
	}
	// A device, pipe or socket is not copied.
	return fmt.Errorf("/%s is not a file, directory or link: not copied", sp)
}

func cpOwn(dst cpEnd, p string, link bool) error {
	if dst.owner < 0 {
		return nil
	}
	var err error
	if link {
		err = dst.root.Lchown(p, dst.owner, dst.owner)
	} else {
		err = dst.root.Chown(p, dst.owner, dst.owner)
	}
	return cpErr(p, err)
}

// cpErr says which path an error is of, as the side it is on names it.
func cpErr(p string, err error) error {
	if err == nil {
		return nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("/%s: %w", p, pe.Err)
	}
	return fmt.Errorf("/%s: %w", p, err)
}
