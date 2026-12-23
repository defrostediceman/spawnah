// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A file or a directory, either way between the host and a container,
// where the container's links lead nowhere outside it.
func TestCp(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[container.web]\nimage = \"x\"\n[vm.db]\nimage = \"y\"\n")
	f.env.proc = t.TempDir()
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("42\n"), nil
	}
	ctRoot, hostDir := t.TempDir(), t.TempDir()
	write := func(p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, p string) {
		t.Helper()
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(f.env.proc, "42"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(ctRoot, filepath.Join(f.env.proc, "42", "root"))
	// Root in the container is this test's user, so that it may be given
	// what is copied in.
	me := strconv.Itoa(os.Getuid())
	write(filepath.Join(f.env.proc, "42", "uid_map"), "0 "+me+" 65536\n")
	write(filepath.Join(f.env.proc, "42", "gid_map"), "0 "+strconv.Itoa(os.Getgid())+" 65536\n")
	write(filepath.Join(f.env.proc, "42", "cgroup"), "0::/system.slice/spawnah-lab-ct-web.service/payload\n")

	write(filepath.Join(ctRoot, "etc/hostname"), "web\n")
	write(filepath.Join(ctRoot, "srv/site/index.html"), "hi")
	link("index.html", filepath.Join(ctRoot, "srv/site/home.html"))
	if err := os.MkdirAll(filepath.Join(ctRoot, "tmp"), 0o777); err != nil {
		t.Fatal(err)
	}
	// What the container could make to send a copy out of it.
	link("/etc", filepath.Join(ctRoot, "tmp/abs"))
	link("../../../../../../../etc", filepath.Join(ctRoot, "tmp/up"))
	link("/etc/hostname", filepath.Join(ctRoot, "tmp/hn"))
	write(filepath.Join(hostDir, "notes.txt"), "notes")
	write(filepath.Join(hostDir, "conf/a.conf"), "a")

	cp := func(from, to string) (int, string) {
		f.out.Reset()
		return run(f.env, []string{"cp", "-f", f.specPath, from, to}), f.out.String()
	}
	read := func(p string) string {
		data, err := os.ReadFile(p)
		if err != nil {
			return "missing: " + err.Error()
		}
		return string(data)
	}

	for _, c := range [][2]string{
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp"},
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp/renamed.txt"},
		{filepath.Join(hostDir, "conf"), "web:/etc/"},
		{filepath.Join(hostDir, "conf"), "web:/srv/conf2"},
		// Through the container's links, absolute or not, and staying in it.
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp/abs/via-abs"},
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp/up/via-up"},
		{filepath.Join(hostDir, "notes.txt"), "web:/../../tmp/dots"},
	} {
		if code, out := cp(c[0], c[1]); code != exitOK {
			t.Fatalf("%v: code %d\n%s", c, code, out)
		}
	}
	for p, want := range map[string]string{
		"tmp/notes.txt": "notes", "tmp/renamed.txt": "notes", "etc/conf/a.conf": "a", "srv/conf2/a.conf": "a",
		"etc/via-abs": "notes", "etc/via-up": "notes", "tmp/dots": "notes",
	} {
		if got := read(filepath.Join(ctRoot, p)); got != want {
			t.Errorf("%s: %q", p, got)
		}
	}
	if fi, err := os.Stat(filepath.Join(ctRoot, "tmp/notes.txt")); err != nil || fi.Mode().Perm() != 0o640 ||
		strconv.Itoa(int(fi.Sys().(*syscall.Stat_t).Uid)) != me {
		t.Errorf("mode or owner: %v %v", fi, err)
	}

	for _, c := range [][2]string{
		{"web:/etc/hostname", hostDir},
		{"web:/tmp/hn", filepath.Join(hostDir, "hn")},
		{"web:/srv/site", filepath.Join(hostDir, "site")},
	} {
		if code, out := cp(c[0], c[1]); code != exitOK {
			t.Fatalf("%v: code %d\n%s", c, code, out)
		}
	}
	if read(filepath.Join(hostDir, "hostname")) != "web\n" || read(filepath.Join(hostDir, "hn")) != "web\n" || read(filepath.Join(hostDir, "site/index.html")) != "hi" {
		t.Errorf("out: %v", []string{read(filepath.Join(hostDir, "hostname")), read(filepath.Join(hostDir, "hn"))})
	}
	if l, err := os.Readlink(filepath.Join(hostDir, "site/home.html")); err != nil || l != "index.html" {
		t.Errorf("link: %q %v", l, err)
	}

	// The name given, not what a link led to: as localtime, not Berlin.
	if code, out := cp("web:/tmp/hn", hostDir+"/"); code != exitOK || read(filepath.Join(hostDir, "hn")) != "web\n" {
		t.Errorf("by the name given: code %d\n%s", code, out)
	}
	if code, out := cp("web:/srv/site/.", filepath.Join(hostDir, "contents")); code != exitOK || read(filepath.Join(hostDir, "contents/index.html")) != "hi" {
		t.Errorf("contents: code %d\n%s", code, out)
	}

	// Out, nothing anyone may write to is made on the host; and a host
	// directory that is there keeps its mode.
	if err := os.MkdirAll(filepath.Join(ctRoot, "open"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ctRoot, "open"), 0o777); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(ctRoot, "open/f"), "f")
	if err := os.Chmod(filepath.Join(ctRoot, "open/f"), 0o666); err != nil {
		t.Fatal(err)
	}
	if code, out := cp("web:/open", hostDir); code != exitOK {
		t.Fatalf("open: code %d\n%s", code, out)
	}
	for p, want := range map[string]os.FileMode{"open": 0o755, "open/f": 0o644} {
		if fi, err := os.Stat(filepath.Join(hostDir, p)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	if err := os.Chmod(filepath.Join(hostDir, "open"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out := cp("web:/open", hostDir); code != exitOK {
		t.Fatalf("open again: code %d\n%s", code, out)
	}
	if fi, err := os.Stat(filepath.Join(hostDir, "open")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("mode of one there: %v %v", fi.Mode(), err)
	}

	// A link left on the host by an earlier copy is replaced, not written
	// through, when the container has made a directory of that name since.
	outside := t.TempDir()
	write(filepath.Join(outside, "shadow"), "host's")
	if err := os.MkdirAll(filepath.Join(ctRoot, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(outside, filepath.Join(ctRoot, "data/x"))
	if code, out := cp("web:/data", hostDir); code != exitOK {
		t.Fatalf("data: code %d\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(ctRoot, "data/x")); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(ctRoot, "data/x/shadow"), "container's")
	if code, out := cp("web:/data", hostDir); code != exitOK {
		t.Fatalf("data again: code %d\n%s", code, out)
	}
	if read(filepath.Join(outside, "shadow")) != "host's" || read(filepath.Join(hostDir, "data/x/shadow")) != "container's" {
		t.Errorf("written through a link: %q", read(filepath.Join(outside, "shadow")))
	}
	// In, a link in a directory copied over is replaced, not written
	// through; the path given is followed, as the container follows it.
	if err := os.MkdirAll(filepath.Join(ctRoot, "srv/conf2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ctRoot, "srv/conf2/a.conf")); err != nil {
		t.Fatal(err)
	}
	link("/etc/hostname", filepath.Join(ctRoot, "srv/conf2/a.conf"))
	if code, out := cp(hostDir+"/conf/.", "web:/srv/conf2"); code != exitOK {
		t.Fatalf("over a link: code %d\n%s", code, out)
	}
	if read(filepath.Join(ctRoot, "etc/hostname")) != "web\n" || read(filepath.Join(ctRoot, "srv/conf2/a.conf")) != "a" {
		t.Errorf("written through a link in the container: %q", read(filepath.Join(ctRoot, "etc/hostname")))
	}
	link("/etc/hostname", filepath.Join(ctRoot, "tmp/named"))
	if code, out := cp(filepath.Join(hostDir, "notes.txt"), "web:/tmp/named"); code != exitOK || read(filepath.Join(ctRoot, "etc/hostname")) != "notes" {
		t.Errorf("the path given: code %d\n%s", code, out)
	}
	// A pipe is not opened, alone or in a directory, so nothing waits on it.
	if err := syscall.Mkfifo(filepath.Join(ctRoot, "tmp/fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := cp("web:/tmp/fifo", hostDir); code != exitError || !strings.Contains(out, "not copied: /") || !strings.Contains(out, "not a file, directory or link") {
		t.Errorf("fifo: code %d\n%s", code, out)
	}

	write(filepath.Join(ctRoot, "tmp/keep"), "keep")
	for _, c := range []struct {
		from, to, want string
	}{
		{"web:/a", "web:/b", "not between two"},
		{"/a", "/b", "NAME:PATH"},
		{"db:/a", "/b", "VM db is not supported yet"},
		{"web:/nope", hostDir, "/nope: no such file"},
		{filepath.Join(hostDir, "notes.txt"), "web:/nodir/x", "/nodir: no such directory"},
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp/new/", "/tmp/new: no such directory"},
		// A file is no directory: cp writes nothing over it.
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp/keep/", "/tmp/keep: not a directory"},
		{filepath.Join(hostDir, "conf"), "web:/etc/hostname", "cannot copy directory"},
	} {
		if code, out := cp(c.from, c.to); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%s %s: code %d\n%s", c.from, c.to, code, out)
		}
	}
	if got := read(filepath.Join(ctRoot, "tmp/keep")); got != "keep" {
		t.Errorf("a file written over as a directory: %q", got)
	}
	// A user namespace nspawn did not make, such as one the init made
	// itself with no map, or a nested one: never the host's root.
	for _, m := range []string{"", "0 0 4294967295\n", "0 " + me + " 1\n", "1 " + me + " 65536\n"} {
		write(filepath.Join(f.env.proc, "42", "uid_map"), m)
		if code, out := cp("web:/etc/hostname", hostDir); code != exitError || !strings.Contains(out, "not in the user namespace nspawn gave it") {
			t.Errorf("uid_map %q: code %d\n%s", m, code, out)
		}
	}
	write(filepath.Join(f.env.proc, "42", "uid_map"), "0 "+me+" 65536\n")

	// One whose number has passed to another unit's process is not it.
	write(filepath.Join(f.env.proc, "42", "cgroup"), "0::/system.slice/other.service\n")
	if code, out := cp("web:/etc/hostname", hostDir); code != exitError || !strings.Contains(out, "is not running") {
		t.Errorf("not the container's: code %d\n%s", code, out)
	}
}

// A pipe put where a directory was is refused, not waited on.
func TestCpOpenDirPipe(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	fi, err := root.Lstat("d")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "d"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() {
		_, err := openSubdir(root, "d", fi)
		done <- err
	}()
	go func() {
		_, err := openDir(root, "d")
		done <- err
	}()
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Error("a pipe was opened as a directory")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("waited on a pipe")
		}
	}
}

// Holes stay holes, no more is copied than was seen, and an end stops it.
func TestCpData(t *testing.T) {
	dir := t.TempDir()
	in, err := os.Create(filepath.Join(dir, "in"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if _, err := in.WriteAt([]byte("start"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := in.WriteAt([]byte("end"), 1<<30); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := copyData(context.Background(), out, in, 1<<30+3); err != nil {
		t.Fatal(err)
	}
	fi, err := out.Stat()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	if _, err := out.ReadAt(buf, 1<<30); err != nil || string(buf) != "end" || fi.Size() != 1<<30+3 {
		t.Errorf("size %d, end %q, %v", fi.Size(), buf, err)
	}
	if used := fi.Sys().(*syscall.Stat_t).Blocks * 512; used > 1<<20 {
		t.Errorf("holes filled: %d bytes used", used)
	}
	// Only what it held when looked at.
	short, err := os.Create(filepath.Join(dir, "short"))
	if err != nil {
		t.Fatal(err)
	}
	defer short.Close()
	if err := copyData(context.Background(), short, in, 3); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "short")); string(data) != "sta" {
		t.Errorf("short: %q", data)
	}
	// Shorter than it was seen to be: not made up to that size.
	grown, err := os.Create(filepath.Join(dir, "grown"))
	if err != nil {
		t.Fatal(err)
	}
	defer grown.Close()
	if err := copyData(context.Background(), grown, in, 1<<31); !errors.Is(err, errChanged) {
		t.Errorf("shrunk: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	again, err := os.Create(filepath.Join(dir, "again"))
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if err := copyData(ctx, again, in, 1<<30+3); !errors.Is(err, errInterrupted) {
		t.Errorf("interrupted: %v", err)
	}
}
