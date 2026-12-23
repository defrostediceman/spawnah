// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package image

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/hint"
)

type fakeUnpack struct {
	digest  string
	calls   []string
	failTar bool
	// during runs once, as the first tar unpacks.
	during func()
}

func (p *fakeUnpack) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	p.calls = append(p.calls, call)
	switch {
	case strings.Contains(call, "{{.Digest}} {{.Id}}"):
		return []byte(p.digest + " 1d" + p.digest[7:] + "\n"), nil
	case strings.Contains(call, "{{json .Config}}"):
		return []byte(`{"Env":["PATH=/bin"],"Cmd":["caddy","run"],"WorkingDir":"/srv","ExposedPorts":{"80/tcp":{}}}`), nil
	case strings.HasPrefix(call, "podman create"):
		return []byte("c0ffee\n"), nil
	case strings.HasPrefix(call, "podman export"):
		return nil, os.WriteFile(args[2], []byte("tar"), 0o600)
	case name == "tar":
		if p.failTar {
			return nil, errors.New("tar: out of space")
		}
		if f := p.during; f != nil {
			p.during = nil
			f()
		}
		dir := args[slices.Index(args, "--directory")+1]
		return nil, os.WriteFile(filepath.Join(dir, "hello"), []byte("hi"), 0o644)
	}
	return nil, nil
}

func TestTreeUnpacksOnceAndCaches(t *testing.T) {
	p := &fakeUnpack{digest: "sha256:" + strings.Repeat("a", 64)}
	cache := filepath.Join(t.TempDir(), "images")
	b := &Builder{Run: p.run, CacheDir: cache, Logf: t.Logf}
	tree, err := b.Tree(context.Background(), "docker.io/library/caddy:2", true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tree.Config.Cmd, []string{"caddy", "run"}) || tree.Config.WorkingDir != "/srv" || tree.Digest != p.digest {
		t.Errorf("tree = %+v", tree)
	}
	if got, err := os.ReadFile(filepath.Join(tree.Root(cache), "hello")); err != nil || string(got) != "hi" {
		t.Errorf("unpacked: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(tree.Root(cache), "..", "image.tar")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the archive was kept: %v", err)
	}
	want := []string{"podman pull --quiet -- docker.io/library/caddy:2", "{{.Digest}}", "{{json .Config}}",
		"podman create --quiet --image-volume=ignore --entrypoint=/spawnah-never-run -- 1daaaa", "podman export --output", "tar --extract", "--xattrs",
		"podman rm --force --volumes -- c0ffee"}
	all := strings.Join(p.calls, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("no %q in:\n%s", w, all)
		}
	}

	n := len(p.calls)
	again, err := b.Tree(context.Background(), "docker.io/library/caddy:2", false)
	if err != nil || again.Name != tree.Name || !slices.Equal(again.Config.Cmd, tree.Config.Cmd) {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if len(p.calls) != n+2 || !strings.Contains(p.calls[n], "--policy=newer") {
		t.Errorf("calls the second time: %q", p.calls[n:])
	}
	trees, err := Trees(cache)
	if err != nil || len(trees) != 1 || trees[0].Image != "docker.io/library/caddy:2" || trees[0].OnDisk == 0 {
		t.Errorf("trees = %+v, %v", trees, err)
	}

	p.digest = "sha256:" + strings.Repeat("b", 64)
	other, err := b.Tree(context.Background(), "docker.io/library/caddy:2", false)
	if err != nil || other.Name == tree.Name {
		t.Errorf("other = %+v, %v", other, err)
	}
	// One whose note cannot be read, or whose removal was cut short, is
	// unpacked again over what is left of it.
	p.digest = "sha256:" + strings.Repeat("a", 64)
	if err := os.WriteFile(filepath.Join(cache, TreeDir, tree.Name, "image.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	n = len(p.calls)
	redone, err := b.Tree(context.Background(), "docker.io/library/caddy:2", false)
	if err != nil || redone.Name != tree.Name || !strings.Contains(strings.Join(p.calls[n:], "\n"), "tar --extract") {
		t.Errorf("redone = %+v, %v; calls %q", redone, err, p.calls[n:])
	}
	if err := RemoveTree(cache, tree.Name); err != nil {
		t.Fatal(err)
	}
	if trees, _ := Trees(cache); len(trees) != 1 || trees[0].Name != other.Name {
		t.Errorf("after removing one: %+v", trees)
	}
}

// Two `up`s unpack one image at once: the tree the first to finish put in
// place, which a container may already run from, is kept.
func TestTreeUnpackedTwiceAtOnceKeepsTheFirst(t *testing.T) {
	p := &fakeUnpack{digest: "sha256:" + strings.Repeat("a", 64)}
	cache := t.TempDir()
	b := &Builder{Run: p.run, CacheDir: cache, Logf: t.Logf}
	var first Tree
	p.during = func() {
		var err error
		if first, err = b.Tree(context.Background(), "x:1", false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(first.Root(cache), "in-use"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	second, err := b.Tree(context.Background(), "x:1", false)
	if err != nil {
		t.Fatal(err)
	}
	if second.Name != first.Name || second.Digest != first.Digest {
		t.Errorf("second = %+v, first = %+v", second, first)
	}
	if _, err := os.Stat(filepath.Join(first.Root(cache), "in-use")); err != nil {
		t.Errorf("the tree in use was replaced: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(cache, TreeDir))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".unpack-") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

func TestTreeFailedUnpackLeavesNothing(t *testing.T) {
	p := &fakeUnpack{digest: "sha256:" + strings.Repeat("a", 64), failTar: true}
	cache := t.TempDir()
	b := &Builder{Run: p.run, CacheDir: cache, Logf: t.Logf}
	if _, err := b.Tree(context.Background(), "x:1", false); err == nil {
		t.Fatal("want error")
	}
	entries, err := os.ReadDir(filepath.Join(cache, TreeDir))
	if err != nil || len(entries) != 0 {
		t.Errorf("after a failed unpack: %v, %v", entries, err)
	}
	if !strings.Contains(strings.Join(p.calls, "\n"), "podman rm --force --volumes -- c0ffee") {
		t.Errorf("the container was not removed: %q", p.calls)
	}
}

// One built on this host is never pulled, even when the plan asked what it
// is now: podman would look for a registry at localhost.
func TestLocalImageIsNotPulled(t *testing.T) {
	p := &fakeUnpack{digest: "sha256:" + strings.Repeat("c", 64)}
	cache := filepath.Join(t.TempDir(), "images")
	b := &Builder{Run: p.run, CacheDir: cache, Logf: t.Logf}
	if _, err := b.Tree(context.Background(), "localhost/web:1", true); err != nil {
		t.Fatal(err)
	}
	for _, c := range p.calls {
		if strings.HasPrefix(c, "podman pull") {
			t.Errorf("pulled: %s", c)
		}
	}
	if d, err := LocalDigest(context.Background(), func(context.Context, string, ...string) ([]byte, error) {
		return []byte(p.digest + "\n"), nil
	}, "localhost/web:1"); err != nil || d != p.digest {
		t.Errorf("digest %q, %v", d, err)
	}
	missing := func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("image not known")
	}
	_, err := LocalDigest(context.Background(), missing, "localhost/web:1")
	if err == nil || !strings.Contains(err.Error(), "localhost/web:1 is not on this host") || !strings.Contains(hint.Of(err), "sudo podman build -t localhost/web:1 .") {
		t.Errorf("missing: %v; %s", err, hint.Of(err))
	}
	b.Run = missing
	if _, err := b.Tree(context.Background(), "localhost/gone:1", false); err == nil || !strings.Contains(hint.Of(err), "sudo podman build") {
		t.Errorf("tree of a missing one: %v", err)
	}
}
