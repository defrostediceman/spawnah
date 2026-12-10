// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A disk file is taken in by its sha256, kept while a VM's disk_import names
// it, and a spec naming one that is not there is refused.
func TestImportCommand(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	format := `{"format":"qcow2"}`
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "qemu-img" || args[0] != "info" {
			return nil, errors.New("unexpected " + name)
		}
		return []byte(format), nil
	}
	src := filepath.Join(f.dir, "old.qcow2")
	if err := os.WriteFile(src, []byte("a qcow2"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("a qcow2"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	cmd := func(args ...string) (int, string) {
		f.out.Reset()
		return run(f.env, args), f.out.String()
	}

	if code, out := cmd("import", src); code != exitOK || out != digest+"  7\n" {
		t.Fatalf("import: code %d\n%s", code, out)
	}
	if code, out := cmd("import", "--json", "--digest", digest, "--size", "7", src); code != exitOK || !strings.Contains(out, `"digest": "`+digest+`"`) {
		t.Errorf("again: code %d\n%s", code, out)
	}
	format = `{"format":"qcow2","backing-filename":"/etc/shadow"}`
	other := filepath.Join(f.dir, "other.qcow2")
	if err := os.WriteFile(other, []byte("another"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := cmd("import", other); code != exitError || !strings.Contains(out, other+" reads a backing file") || strings.Contains(out, ".import-") {
		t.Errorf("backing file: code %d\n%s", code, out)
	}
	f.env.root = false
	if code, out := cmd("import", src); code != exitError || !strings.Contains(out, "must be run as root") {
		t.Errorf("not root: code %d\n%s", code, out)
	}
	f.env.root = true

	f.writeSpec("project = \"lab\"\n[vm.old]\ndisk_import = \"" + digest + "\"\n")
	if code, out := cmd("plan", "-f", f.specPath); code != exitChanges {
		t.Errorf("plan: code %d\n%s", code, out)
	}
	f.install()
	hexd := strings.TrimPrefix(digest, "sha256:")
	if code, out := cmd("images"); code != exitOK || !strings.Contains(out, digest) || !strings.Contains(out, "lab/old") {
		t.Errorf("images: code %d\n%s", code, out)
	}
	if code, out := cmd("images", "rm", hexd[:8]); code != exitError || !strings.Contains(out, "imported disk VMs were copied from: lab/old") {
		t.Errorf("rm in use: code %d\n%s", code, out)
	}
	if code, out := cmd("images", "prune"); code != exitOK || !strings.Contains(out, "0 imported disk(s) removed; 1 kept") {
		t.Errorf("prune: code %d\n%s", code, out)
	}

	missing := "sha256:" + strings.Repeat("0", 64)
	f.writeSpec("project = \"lab\"\n[vm.old]\ndisk_import = \"" + missing + "\"\n")
	if code, out := cmd("plan", "-f", f.specPath); code != exitError || !strings.Contains(out, "no disk "+missing+" has been imported") ||
		!strings.Contains(out, "sudo spawnah import FILE") {
		t.Errorf("missing: code %d\n%s", code, out)
	}

	// Once no VM names it, it goes with a prune.
	if err := os.Remove(filepath.Join(f.env.unitDir, "spawnah-lab-vm-old.service")); err != nil {
		t.Fatal(err)
	}
	if code, out := cmd("images", "rm", "sha256:"+hexd); code != exitOK || !strings.Contains(out, "removed "+hexd) {
		t.Errorf("rm: code %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(f.env.cacheDir, "imports", hexd)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("still there: %v", err)
	}
}
