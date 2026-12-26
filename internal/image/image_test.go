// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testDigest = "sha256:af8c13aa0d365ceb9bc82f0245da840e21efc9c95e9e809c572cf4bdc1d48cb4"
	testID     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type fakePodman struct {
	calls   []string
	failRun bool
}

func (p *fakePodman) run(_ context.Context, name string, args ...string) ([]byte, error) {
	p.calls = append(p.calls, name+" "+strings.Join(args, " "))
	switch args[0] {
	case "pull":
		return []byte("imageid\n"), nil
	case "image":
		if strings.Contains(p.calls[len(p.calls)-1], "{{.Id}}") {
			return []byte(testDigest + " " + testID + "\n"), nil
		}
		return []byte(testDigest + "\n"), nil
	case "run":
		if p.failRun {
			return nil, errors.New("exit status 1")
		}
		for i, a := range args {
			if a == "-v" && strings.HasSuffix(args[i+1], ":/output") {
				disk := filepath.Join(strings.TrimSuffix(args[i+1], ":/output"), "disk.raw")
				f, err := os.OpenFile(disk, os.O_WRONLY, 0)
				if err != nil {
					return nil, err
				}
				defer f.Close()
				_, err = f.WriteAt([]byte("installed"), 4096)
				return nil, err
			}
		}
		return nil, errors.New("no /output mount")
	}
	return nil, errors.New("unexpected command")
}

func TestBaseBuildsOnceAndCaches(t *testing.T) {
	p := &fakePodman{}
	b := &Builder{Run: p.run, CacheDir: filepath.Join(t.TempDir(), "images"), Logf: t.Logf}
	const size = 1 << 20

	base, err := b.Base(context.Background(), "quay.io/example/os:1", size, Options{}, false)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(base)
	if err != nil || info.Size() != size {
		t.Fatalf("base disk: %v, %v", info, err)
	}
	if len(p.calls) != 3 || !strings.Contains(p.calls[2], "/output "+testID+" bootc install to-disk --target-imgref quay.io/example/os:1 --skip-fetch-check "+
		"--via-loopback --generic-image --filesystem xfs --wipe /output/disk.raw") {
		t.Errorf("calls = %q", p.calls)
	}

	again, err := b.Base(context.Background(), "quay.io/example/os:1", size, Options{}, false)
	if err != nil || again != base {
		t.Fatalf("second call: %s, %v", again, err)
	}
	if len(p.calls) != 5 {
		t.Errorf("cached build ran the install again: %q", p.calls)
	}

	other, err := b.Base(context.Background(), "quay.io/example/os:1", 2*size, Options{}, false)
	if err != nil || other == base {
		t.Errorf("a different size reused the disk: %s, %v", other, err)
	}
}

// TestBaseInstallsTheImageItInspected moves the tag between the inspect and
// the install: the disk must hold what it is filed under, and follow the tag.
func TestBaseInstallsTheImageItInspected(t *testing.T) {
	const (
		ref = "quay.io/example/os:1"
		d1  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		d2  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		id1 = "id1111"
		id2 = "id2222"
	)
	tag := struct{ digest, id string }{d1, id1}
	var install []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "pull":
			return nil, nil
		case "image":
			out := tag.digest
			if strings.Contains(strings.Join(args, " "), "{{.Id}}") {
				out += " " + tag.id
			}
			tag.digest, tag.id = d2, id2
			return []byte(out + "\n"), nil
		case "run":
			install = args
			var img, work string
			for i, a := range args {
				if a == "-v" && strings.HasSuffix(args[i+1], ":/output") {
					work = strings.TrimSuffix(args[i+1], ":/output")
				}
				if a == "bootc" {
					img = args[i-1]
				}
			}
			got := map[string]string{ref: tag.digest, id1: d1, id2: d2}[img]
			f, err := os.OpenFile(filepath.Join(work, "disk.raw"), os.O_WRONLY, 0)
			if err != nil {
				return nil, err
			}
			defer f.Close()
			_, err = f.WriteAt([]byte(got), 0)
			return nil, err
		}
		return nil, errors.New("unexpected command")
	}
	b := &Builder{Run: run, CacheDir: filepath.Join(t.TempDir(), "images"), Logf: t.Logf}
	base, err := b.Base(context.Background(), ref, 1<<20, Options{}, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.TrimRight(data[:len(d1)], "\x00")); got != BuiltFrom(base) {
		t.Errorf("the cached disk recorded as built from %s holds %s", BuiltFrom(base), got)
	}
	if !strings.Contains(strings.Join(install, " "), " bootc install to-disk --target-imgref "+ref+" ") {
		t.Errorf("install = %q; want it to follow %s", install, ref)
	}
}

func TestBaseFailedBuildLeavesNothing(t *testing.T) {
	p := &fakePodman{failRun: true}
	cache := filepath.Join(t.TempDir(), "images")
	b := &Builder{Run: p.run, CacheDir: cache, Logf: t.Logf}
	if _, err := b.Base(context.Background(), "quay.io/example/os:1", 1<<20, Options{}, false); err == nil {
		t.Fatal("want error")
	}
	entries, err := os.ReadDir(cache)
	if err != nil || len(entries) != 0 {
		t.Errorf("cache after a failed build: %v, %v", entries, err)
	}
}

func TestBaseRejectsOddDigest(t *testing.T) {
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte("<none>\n"), nil
	}
	b := &Builder{Run: run, CacheDir: t.TempDir(), Logf: t.Logf}
	if _, err := b.Base(context.Background(), "x", 1<<20, Options{}, false); err == nil || !strings.Contains(err.Error(), "unexpected answer") {
		t.Errorf("err = %v", err)
	}
}

func TestClone(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.raw")
	const size = 8 << 20
	if err := createSparse(base, size); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(base, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int64{0, 3 << 20, size - 5} {
		if _, err := f.WriteAt([]byte("hello"), off); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	dst := filepath.Join(dir, "vm.raw")
	if err := Clone(base, dst); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(base)
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(want, got) {
		t.Error("clone differs from base")
	}
	if err := Clone(base, dst); err == nil {
		t.Error("clone overwrote an existing disk")
	}

	// The fallback copy must give the same bytes where reflinks do not exist.
	in, _ := os.Open(base)
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, "copy.raw"))
	if err != nil {
		t.Fatal(err)
	}
	if err := copySparse(out, in); err != nil {
		t.Fatal(err)
	}
	out.Close()
	if copied, _ := os.ReadFile(out.Name()); !bytes.Equal(want, copied) {
		t.Error("sparse copy differs from base")
	}
}

func TestAuthFileGoesToPull(t *testing.T) {
	auth := filepath.Join(t.TempDir(), "auth.json")
	p := &fakePodman{}
	b := &Builder{Run: p.run, CacheDir: t.TempDir(), AuthFile: auth, Logf: t.Logf}
	// A login file that is not there is reported before podman is asked.
	if _, err := b.Base(context.Background(), "registry.example/private/os:1", 1<<20, Options{}, false); err == nil || len(p.calls) != 0 {
		t.Fatalf("err = %v, calls = %q", err, p.calls)
	}
	if err := os.WriteFile(auth, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Base(context.Background(), "registry.example/private/os:1", 1<<20, Options{}, false); err != nil {
		t.Fatal(err)
	}
	if want := "podman pull --quiet --policy=newer --authfile=" + auth + " -- registry.example/private/os:1"; p.calls[0] != want {
		t.Errorf("pull = %q; want %q", p.calls[0], want)
	}
}

func TestInstallOptions(t *testing.T) {
	p := &fakePodman{}
	b := &Builder{Run: p.run, CacheDir: t.TempDir(), Logf: t.Logf}
	opts := Options{Filesystem: "ext4", Bootloader: "systemd", Composefs: true, KernelArgs: []string{"console=ttyS0", "-quiet"}}
	with, err := b.Base(context.Background(), "quay.io/example/os:1", 1<<20, opts, false)
	if err != nil {
		t.Fatal(err)
	}
	want := "bootc install to-disk --target-imgref quay.io/example/os:1 --skip-fetch-check " +
		"--via-loopback --generic-image --filesystem ext4 --wipe " +
		"--bootloader systemd --composefs-backend --karg=console=ttyS0 --karg=-quiet /output/disk.raw"
	if !strings.HasSuffix(p.calls[len(p.calls)-1], want) {
		t.Errorf("install = %q", p.calls[len(p.calls)-1])
	}
	// Each set of options has a disk of its own.
	plain, err := b.Base(context.Background(), "quay.io/example/os:1", 1<<20, Options{}, false)
	if err != nil || plain == with {
		t.Errorf("default disk %s, with options %s, %v", plain, with, err)
	}
	if cacheKey("", testDigest, 1<<20, Options{}) != cacheKey("", testDigest, 1<<20, Options{Filesystem: "xfs"}) {
		t.Error("xfs said outright is not the default's disk")
	}
	// Disks cached on hosts are named by this: a change here builds every
	// one of them again. Not to be updated to make a test pass.
	for name, want := range map[string]string{"": "216de6ed9917640b2b4899d6aaab35a0", "quay.io/example/os:1": "9ce6410762674eb4b4b3d680eee73657"} {
		if got := cacheKey(name, testDigest, 1<<20, Options{}); got != want {
			t.Errorf("the default disk's cache key for %q changed: %s", name, got)
		}
	}
}

// Two names for one image each have a disk of their own, as the guest upgrades
// itself along the name its disk was installed with.
func TestCachedDiskIsOneNames(t *testing.T) {
	const size = 1 << 20
	base := func(b *Builder, name string) string {
		t.Helper()
		path, err := b.Base(context.Background(), name, size, Options{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := noteOf(path); got.Image != name || got.Digest != testDigest {
			t.Errorf("%s was given a disk noted as %+v", name, got)
		}
		return path
	}
	installs := func(p *fakePodman) string {
		var names []string
		for _, c := range p.calls {
			if _, after, ok := strings.Cut(c, "--target-imgref "); ok {
				names = append(names, strings.Fields(after)[0])
			}
		}
		return strings.Join(names, " ")
	}
	const tag, other, pinned = "quay.io/example/os:1", "quay.io/example/os:stable", "quay.io/example/os@" + testDigest

	p := &fakePodman{}
	b := &Builder{Run: p.run, CacheDir: t.TempDir(), Logf: t.Logf}
	paths := map[string]bool{}
	for range 2 {
		for _, name := range []string{tag, other, pinned} {
			paths[base(b, name)] = true
		}
	}
	if got := installs(p); len(paths) != 3 || got != tag+" "+other+" "+pinned {
		t.Errorf("%d disks, installed as %s", len(paths), got)
	}
	if cached, err := List(b.CacheDir); err != nil || len(cached) != 3 {
		t.Errorf("listed %+v, %v", cached, err)
	}

	// A disk cached before its key held the name goes on serving the name in
	// its note, whichever that is, and no other; with no note, none.
	p = &fakePodman{}
	b = &Builder{Run: p.run, CacheDir: t.TempDir(), Logf: t.Logf}
	old := filepath.Join(b.CacheDir, cacheKey("", testDigest, size, Options{})+".raw")
	if err := errors.Join(createSparse(old, size), writeNote(old, tag, testDigest, Options{})); err != nil {
		t.Fatal(err)
	}
	if base(b, other) == old || base(b, tag) != old || installs(p) != other {
		t.Errorf("beside an older disk of %s, installed as %s", tag, installs(p))
	}
	if err := os.Remove(notePath(old)); err != nil {
		t.Fatal(err)
	}
	if base(b, tag) == old || noteOf(old).Image != "" {
		t.Error("a disk with no note was taken for the name's")
	}
}

// Left to choose, the pull settles for the host's copy; told the registry
// has been seen, it does not.
func TestPullPolicy(t *testing.T) {
	for mustPull, want := range map[bool]string{
		false: "podman pull --quiet --policy=newer -- quay.io/example/os:1",
		true:  "podman pull --quiet -- quay.io/example/os:1",
	} {
		p := &fakePodman{}
		b := &Builder{Run: p.run, CacheDir: t.TempDir(), Logf: t.Logf}
		if _, err := b.Base(context.Background(), "quay.io/example/os:1", 1<<20, Options{}, mustPull); err != nil {
			t.Fatal(err)
		}
		if p.calls[0] != want {
			t.Errorf("mustPull %v: pull = %q; want %q", mustPull, p.calls[0], want)
		}
	}
}

func TestTakeNext(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("disk.raw", "old")
	write("efi-vars", "vars")
	write("efi-vars-secure-boot", "vars")
	write("efi-vars-own-0123456789abcdef", "vars")
	if err := os.Mkdir(filepath.Join(dir, "tpm"), 0o700); err != nil {
		t.Fatal(err)
	}
	if took, err := TakeNext(dir); took || err != nil {
		t.Fatalf("took %v, %v", took, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tpm")); err != nil {
		t.Error("the TPM's state went with no disk to change to")
	}
	// A disk waiting: it becomes the disk, and what belonged to the old one
	// goes.
	write("disk.next", "new")
	if took, err := TakeNext(dir); !took || err != nil {
		t.Fatalf("took %v, %v", took, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "disk.raw"))
	if string(data) != "new" {
		t.Errorf("disk.raw = %q", data)
	}
	for _, gone := range []string{"disk.next", "tpm", "efi-vars", "efi-vars-secure-boot", "efi-vars-own-0123456789abcdef"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
}
