// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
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

	// In: a file into a directory, as a new name, and a directory.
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

	// Out: a file, a link the container followed in it, and a directory
	// with its links as links.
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

	for _, c := range []struct {
		from, to, want string
	}{
		{"web:/a", "web:/b", "not between two"},
		{"/a", "/b", "NAME:PATH"},
		{"db:/a", "/b", "VM db is not supported yet"},
		{"web:/nope", hostDir, "/nope: no such file"},
		{filepath.Join(hostDir, "notes.txt"), "web:/nodir/x", "/nodir: no such directory"},
		{filepath.Join(hostDir, "notes.txt"), "web:/tmp/new/", "/tmp/new: no such directory"},
		{filepath.Join(hostDir, "conf"), "web:/etc/hostname", "cannot copy directory"},
	} {
		if code, out := cp(c.from, c.to); code != exitError || !strings.Contains(out, c.want) {
			t.Errorf("%s %s: code %d\n%s", c.from, c.to, code, out)
		}
	}
	// One whose number has passed to another unit's process is not it.
	write(filepath.Join(f.env.proc, "42", "cgroup"), "0::/system.slice/other.service\n")
	if code, out := cp("web:/etc/hostname", hostDir); code != exitError || !strings.Contains(out, "is not running") {
		t.Errorf("not the container's: code %d\n%s", code, out)
	}
}
