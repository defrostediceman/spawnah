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
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
	"golang.org/x/sys/unix"
)

const cpUsage = "usage: spawnah cp [-f FILE] CONTAINER:PATH HOSTPATH, or HOSTPATH CONTAINER:PATH"

// cpSide is one side of a copy, the host's or a running container's.
type cpSide struct {
	// root is the whole of it: / for the host, the container's root.
	root *os.Root
	// user is root in the container, as the host numbers it: what is done
	// on its side is done as that user, with no other rights, so that it
	// reaches nothing the container's root could not, and what is made
	// there is its. -1 on the host's side, where it is done as root.
	user, group int
	// mask is taken off the modes of what is made here.
	mask fs.FileMode
	// skipped is what could not be read here, and was gone past.
	skipped *[]string
	// ctx ends the copy when it is done: Ctrl-C.
	ctx context.Context
}

// do runs f as the side's user, on this thread, which cmdCp has locked.
func (s cpSide) do(f func() error) error {
	if s.user < 0 {
		return f()
	}
	return asUser(s.user, s.group, f)
}

// skip is nothing for what a container's root could not read either, which
// is said at the end, and err itself for anything else.
func (s cpSide) skip(where string, err error) error {
	// What was not there, or not what it was, once opened: changed in the
	// container while it was copied.
	if s.user >= 0 && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)) {
		err = errChanged
	}
	if s.skipped != nil && (s.user >= 0 && errors.Is(err, fs.ErrPermission) || errors.Is(err, errNotCopied) || errors.Is(err, errChanged)) {
		*s.skipped = append(*s.skipped, cpErr(where, err).Error())
		return nil
	}
	return cpErr(where, err)
}

// asUser runs f with this thread's file access that of user id, group id,
// with no other groups and none of root's rights over files; as it was
// after. The thread must be locked: these are the thread's own.
func asUser(uid, gid int, f func() error) error {
	groups, err := unix.Getgroups()
	if err != nil {
		return err
	}
	if err := unix.Setgroups(nil); err != nil && os.Geteuid() == 0 {
		return fmt.Errorf("dropping groups: %w", err)
	}
	prevGID, _ := unix.SetfsgidRetGid(gid)
	prevUID, _ := unix.SetfsuidRetUid(uid)
	defer func() {
		_, _ = unix.SetfsuidRetUid(prevUID)
		_, _ = unix.SetfsgidRetGid(prevGID)
		err := unix.Setgroups(groups)
		// Going on as another user, or without the groups it had, would do
		// the host's side of the copy with rights that are not its own.
		if now, _ := unix.SetfsuidRetUid(-1); now != prevUID || err != nil && os.Geteuid() == 0 {
			panic("spawnah cp: could not take back its own rights")
		}
		if now, _ := unix.SetfsgidRetGid(-1); now != prevGID {
			panic("spawnah cp: could not take back its own rights")
		}
	}()
	// setfsuid says no failure: whether it took is asked.
	if now, _ := unix.SetfsuidRetUid(-1); now != uid {
		return fmt.Errorf("could not act as user %d", uid)
	}
	if now, _ := unix.SetfsgidRetGid(-1); now != gid {
		return fmt.Errorf("could not act as group %d", gid)
	}
	return f()
}

// cpArg is a path as given: the path itself, cleaned and from /, whether
// it ended in a slash, and whether in /. , for a directory's contents.
type cpArg struct {
	path     string
	dir      bool
	contents bool
}

// cmdCp copies a file or a directory between the host and a running
// container, either way, as podman cp does.
//
// The container's side is reached through its init's root on the host. The
// path given is followed there as the container would follow it, and never
// out of it. Below that, nothing is followed on either side: every file,
// directory and link is read and made by its name in a directory already
// open, a link is copied as a link, a file is copied only if it is still the
// regular file it was seen to be, and nothing that is there already is
// written through. So what a container has made of its files, or makes of
// them while they are copied, cannot have a copy written anywhere but where
// it was asked for. What is copied in belongs to root in the container.
func cmdCp(ctx context.Context, e env, cfg *config.Config, from, to string) error {
	srcName, srcPath, srcIn := cpSplit(cfg, from)
	dstName, dstPath, dstIn := cpSplit(cfg, to)
	switch {
	case srcIn && dstIn:
		return hint.New("cp copies between the host and a container, not between two", "copy to the host first, then on")
	case !srcIn && !dstIn:
		return hint.New("cp needs a container's path on one side, as NAME:PATH", "%s; a host path that starts with a name of the spec's is written ./NAME:PATH", cpUsage)
	}
	name := srcName
	if dstIn {
		name = dstName
	}
	if _, ok := cfg.VMs[name]; ok {
		return hint.New(fmt.Sprintf("cp into or out of VM %s is not supported yet", name), "for now: spawnah exec -i %s sh -c 'cat > /path' < file", name)
	}

	ct, err := e.containerRoot(ctx, cfg.Project, name)
	if err != nil {
		return err
	}
	defer ct.root.Close()
	hostRoot, err := os.OpenRoot("/")
	if err != nil {
		return err
	}
	defer hostRoot.Close()
	// Made on the host as root, from what the container had: nothing that
	// anyone else may write to.
	var skipped []string
	host := cpSide{root: hostRoot, user: -1, mask: 0o022, skipped: &skipped}
	ct.skipped = &skipped
	// The container's side is done as its root, which is this thread's
	// alone: it is kept to this goroutine, and never handed back, so that
	// no other goroutine runs on a thread whose rights were changed.
	runtime.LockOSThread()
	host.ctx, ct.ctx = ctx, ctx
	// Interrupted once, the copy ends where it is; a second Ctrl-C ends
	// spawnah there and then, in a read that does not.
	go func() {
		<-ctx.Done()
		signal.Reset(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	}()

	src, dst := host, host
	var sa, da cpArg
	if srcIn {
		src, sa = ct, cpParse(srcPath, "/")
	} else {
		sa = cpParse(from, cwd())
	}
	if dstIn {
		dst, da = ct, cpParse(dstPath, "/")
	} else {
		da = cpParse(to, cwd())
	}
	err = cpCopy(src, sa, dst, da)
	for _, s := range skipped {
		fmt.Fprintf(e.stderr, "spawnah: not copied: %s\n", s)
	}
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		return hint.New(fmt.Sprintf("%d not copied", len(skipped)), "what the container's root may not read without its rights over files is not copied, and nor is a device, pipe or socket")
	}
	return nil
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

// cpParse is p as a cpArg, relative to dir if it is relative.
func cpParse(p, dir string) cpArg {
	a := cpArg{
		contents: p == "." || strings.HasSuffix(p, "/."),
		dir:      strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/."),
	}
	if !path.IsAbs(p) {
		p = path.Join(dir, p)
	}
	a.path = strings.TrimPrefix(path.Clean(p), "/")
	if a.path == "" {
		a.path = "."
	}
	return a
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
func (e env) containerRoot(ctx context.Context, project, name string) (cpSide, error) {
	leader, err := e.containerLeader(ctx, project, name)
	if err != nil {
		return cpSide{}, err
	}
	root, err := os.OpenRoot(filepath.Join(e.proc, strconv.Itoa(leader), "root"))
	if err != nil {
		return cpSide{}, fmt.Errorf("opening %s's root: %w", name, err)
	}
	// Opened, it is that process's for good: whether the process is still
	// the container's init is asked after, so a number that passed to
	// another process since is not taken for it.
	uidMap, uerr := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(leader), "uid_map")) //nolint:gosec // a number
	gidMap, gerr := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(leader), "gid_map")) //nolint:gosec // a number
	if _, ok := e.unitCgroup(leader, project, name); !ok || uerr != nil || gerr != nil {
		_ = root.Close()
		return cpSide{}, containerNotRunning(project, name)
	}
	// Who its root is, as nspawn mapped it: a whole range of the host's,
	// and never the host's root. A map that is not so was not made by
	// nspawn, but by what runs in the container, and is not taken.
	uid, gid := rootOf(uidMap), rootOf(gidMap)
	if uid <= 0 || gid <= 0 {
		_ = root.Close()
		return cpSide{}, hint.New(fmt.Sprintf("%s: its init is not in the user namespace nspawn gave it", resource.MachineName(project, name)),
			"restart it with: spawnah restart %s", name)
	}
	return cpSide{root: root, user: uid, group: gid}, nil
}

// rootOf is the host's number for root in a user namespace with this map,
// if the map gives it a whole range of 65536 of the host's, as nspawn's
// --private-users=pick does; -1 if it does not.
func rootOf(m []byte) int {
	for _, line := range strings.Split(string(m), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "0" {
			continue
		}
		outer, err1 := strconv.Atoi(f[1])
		count, err2 := strconv.Atoi(f[2])
		if err1 == nil && err2 == nil && outer > 0 && count >= 65536 {
			return outer
		}
	}
	return -1
}

// cpCopy copies src to dst as cp -r would: into dst if that is a directory,
// as dst if it is not there yet; with SRC/. , what the directory holds.
func cpCopy(src cpSide, sa cpArg, dst cpSide, da cpArg) error {
	// The paths given are followed, links and all, as each side would:
	// the host's root is /, so that it follows its own as it does.
	var sp, dp string
	if err := src.do(func() (err error) { sp, err = inRoot(src.root, sa.path); return }); err != nil {
		return err
	}
	if err := dst.do(func() (err error) { dp, err = inRoot(dst.root, da.path); return }); err != nil {
		return err
	}
	var sDir *os.Root
	if err := src.do(func() (err error) { sDir, err = openDir(src.root, path.Dir(sp)); return }); err != nil {
		return cpErr(path.Dir(sp), err)
	}
	defer sDir.Close()
	sName := path.Base(sp)
	var sfi fs.FileInfo
	if err := src.do(func() (err error) { sfi, err = sDir.Lstat(sName); return }); err != nil {
		return cpErr(sp, err)
	}
	if (sa.dir || sa.contents) && !sfi.IsDir() {
		return fmt.Errorf("/%s is not a directory", sp)
	}
	// The name it is copied as: the one given, not what a link led to.
	base := path.Base(sa.path)

	var dfi fs.FileInfo
	err := dst.do(func() (err error) { dfi, err = dst.root.Stat(dp); return })
	switch {
	case err == nil && dfi.IsDir() && (sa.contents || sa.path == "."):
		var from *os.Root
		if err := src.do(func() (err error) { from, err = openSubdir(sDir, sName, sfi); return }); err != nil {
			return cpErr(sp, err)
		}
		defer from.Close()
		var to *os.Root
		if err := dst.do(func() (err error) { to, err = openDir(dst.root, dp); return }); err != nil {
			return cpErr(dp, err)
		}
		defer to.Close()
		return cpEach(src, from, dst, to, dp)
	case err == nil && dfi.IsDir():
		return cpInto(src, sDir, sName, sfi, dst, dp, base, path.Join(dp, base))
	case err == nil && sfi.IsDir():
		return fmt.Errorf("cannot copy directory /%s onto file /%s", sp, dp)
	case err == nil:
		// A file onto a file: replaced.
	case errors.Is(err, fs.ErrNotExist):
		if da.dir {
			return fmt.Errorf("/%s: no such directory", dp)
		}
	default:
		return cpErr(dp, err)
	}
	return cpInto(src, sDir, sName, sfi, dst, path.Dir(dp), path.Base(dp), dp)
}

// cpInto copies name in sDir into the directory at dir, as dname.
func cpInto(src cpSide, sDir *os.Root, name string, fi fs.FileInfo, dst cpSide, dir, dname, where string) error {
	var to *os.Root
	if err := dst.do(func() (err error) { to, err = openDir(dst.root, dir); return }); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("/%s: no such directory", dir)
		}
		return cpErr(dir, err)
	}
	defer to.Close()
	return cpNode(src, sDir, name, fi, dst, to, dname, where)
}

// cpNode copies the file, directory or link name in sDir to dname in dDir,
// which was seen as fi. where is its path on the destination side, for
// messages.
func cpNode(src cpSide, sDir *os.Root, name string, fi fs.FileInfo, dst cpSide, dDir *os.Root, dname, where string) error {
	mode := fi.Mode()
	perm := mode.Perm() &^ dst.mask
	switch {
	case mode&fs.ModeSymlink != 0:
		var link string
		if err := src.do(func() (err error) { link, err = sDir.Readlink(name); return }); err != nil {
			return src.skip(where, err)
		}
		return dst.do(func() error {
			if err := clear(dDir, dname, where); err != nil {
				return err
			}
			return cpErr(where, dDir.Symlink(link, dname))
		})

	case mode.IsRegular():
		var in *os.File
		if err := src.do(func() (err error) { in, err = openRegular(sDir, name, fi); return }); err != nil {
			return src.skip(where, err)
		}
		defer in.Close()
		var out *os.File
		if err := dst.do(func() (err error) {
			if err := clear(dDir, dname, where); err != nil {
				return err
			}
			// Made new, never written through what is there.
			out, err = dDir.OpenFile(dname, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
			return cpErr(where, err)
		}); err != nil {
			return err
		}
		// What it held when it was looked at, and no more, holes kept: a
		// file the container goes on writing to, or one mostly hole, does
		// not fill the other side.
		err := copyData(src.ctx, out, in, fi.Size())
		if err == nil {
			err = dst.do(func() error { return out.Chmod(perm) })
		}
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if errors.Is(err, errChanged) {
			// Not left half copied, or made up.
			_ = dst.do(func() error { return dDir.Remove(dname) })
			return src.skip(where, err)
		}
		return cpErr(where, err)

	case mode.IsDir():
		var from *os.Root
		if err := src.do(func() (err error) { from, err = openSubdir(sDir, name, fi); return }); err != nil {
			return src.skip(where, err)
		}
		defer from.Close()
		// A directory that is there is copied into, its mode left as it is.
		made := false
		var into *os.Root
		if err := dst.do(func() error {
			if dfi, err := dDir.Lstat(dname); err != nil || !dfi.IsDir() {
				if err := clear(dDir, dname, where); err != nil {
					return err
				}
				if err := dDir.Mkdir(dname, 0o700); err != nil {
					return cpErr(where, err)
				}
				made = true
			}
			dfi, err := dDir.Lstat(dname)
			if err != nil {
				return cpErr(where, err)
			}
			into, err = openSubdir(dDir, dname, dfi)
			return cpErr(where, err)
		}); err != nil {
			return err
		}
		defer into.Close()
		if err := cpEach(src, from, dst, into, where); err != nil {
			return err
		}
		if !made {
			return nil
		}
		// Its own mode last, once what it holds is in.
		return dst.do(func() error {
			d, err := into.Open(".")
			if err != nil {
				return cpErr(where, err)
			}
			defer d.Close()
			return cpErr(where, d.Chmod(perm))
		})
	}
	// A device, pipe or socket is not copied.
	return src.skip(where, errNotCopied)
}

// cpEach copies everything in from into into, each once.
func cpEach(src cpSide, from *os.Root, dst cpSide, into *os.Root, where string) error {
	var names []string
	if err := src.do(func() error {
		d, err := from.Open(".")
		if err != nil {
			return err
		}
		names, err = d.Readdirnames(-1)
		_ = d.Close()
		return err
	}); err != nil {
		return src.skip(where, err)
	}
	// A directory that changes while it is read can give a name twice.
	seen := map[string]bool{}
	for _, n := range names {
		if err := src.ctx.Err(); err != nil {
			return errInterrupted
		}
		if seen[n] || n == "." || n == ".." || strings.Contains(n, "/") {
			continue
		}
		seen[n] = true
		var fi fs.FileInfo
		err := src.do(func() (err error) { fi, err = from.Lstat(n); return })
		if errors.Is(err, fs.ErrNotExist) {
			continue // gone since
		}
		if err != nil {
			if err := src.skip(path.Join(where, n), err); err != nil {
				return err
			}
			continue
		}
		if err := cpNode(src, from, n, fi, dst, into, n, path.Join(where, n)); err != nil {
			return err
		}
	}
	return nil
}

// clear makes way for name in dir: what is there that is not a directory
// is removed, and not written through.
func clear(dir *os.Root, name, where string) error {
	fi, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return cpErr(where, err)
	case fi.IsDir():
		return fmt.Errorf("/%s is a directory: not replaced by a file or link", where)
	}
	return cpErr(where, dir.Remove(name))
}

// openRegular opens name in dir for reading if it is still the regular file
// fi says: not a link, pipe or device put in its place since, which could
// lead out of the directory, block or never end.
func openRegular(dir *os.Root, name string, fi fs.FileInfo) (*os.File, error) {
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	now, err := f.Stat()
	if err != nil || !now.Mode().IsRegular() || !os.SameFile(now, fi) {
		_ = f.Close()
		return nil, errChanged
	}
	return f, nil
}

// openDir opens the directory at p under root.
//
// Every directory is opened by way of its own ".": so it is opened as a
// directory, and a pipe put in its place is refused, not waited on.
func openDir(root *os.Root, p string) (*os.Root, error) {
	if p == "." || p == "" {
		return root.OpenRoot(".")
	}
	return root.OpenRoot(p + "/.")
}

// openSubdir opens directory name in dir if it is still the directory fi
// says: not a link to one put in its place.
func openSubdir(dir *os.Root, name string, fi fs.FileInfo) (*os.Root, error) {
	sub, err := dir.OpenRoot(name + "/.")
	if err != nil {
		return nil, err
	}
	now, err := sub.Stat(".")
	if err != nil || !now.IsDir() || !os.SameFile(now, fi) {
		_ = sub.Close()
		return nil, errChanged
	}
	return sub, nil
}

var errInterrupted = errors.New("interrupted: what was copied so far is left as it is")

// copyData copies the first size bytes of in to out, which is new and
// empty, skipping in's holes, so that out has the same; stopping when ctx
// ends.
func copyData(ctx context.Context, out, in *os.File, size int64) error {
	r := ctxReader{ctx: ctx, r: in}
	for off := int64(0); off < size; {
		if ctx.Err() != nil {
			return errInterrupted
		}
		data, err := in.Seek(off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) || err == nil && data >= size {
			break // holes to the end
		}
		if err != nil {
			// A file system that does not say where its holes are: all of it.
			data = off
		}
		hole, err := in.Seek(data, unix.SEEK_HOLE)
		if err != nil || hole > size {
			hole = size
		}
		if data < off || hole <= data {
			// Its holes moving as it is read: changed under the copy.
			return errChanged
		}
		if _, err := in.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := out.Seek(data, io.SeekStart); err != nil {
			return err
		}
		n, err := io.CopyN(out, r, hole-data)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n < hole-data {
			break // shorter now than it was
		}
		off = hole
	}
	if err := ctx.Err(); err != nil {
		return errInterrupted
	}
	// Shorter than it was looked at: what is left would be made up.
	if now, err := in.Stat(); err != nil || now.Size() < size {
		return errChanged
	}
	return out.Truncate(size)
}

// ctxReader is r until ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, errInterrupted
	}
	return c.r.Read(p)
}

// errChanged is a file or directory that was not what it had been seen to
// be once opened: changed in the container while it was copied.
var errChanged = errors.New("changed while it was copied")

// errNotCopied is a device, pipe or socket: what cp does not copy.
var errNotCopied = errors.New("not a file, directory or link")

// cpErr says which path an error is of, as its side names it.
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
