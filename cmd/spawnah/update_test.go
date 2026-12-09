// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestUpdateVerifiesBeforeInstall(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("release binaries are for Linux amd64 and arm64")
	}
	var out bytes.Buffer
	payload := []byte("verified release binary")
	sum := fmt.Sprintf("%x", sha256.Sum256(payload))
	var calls [][]string
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := append([]string{name}, args...)
		calls = append(calls, call)
		switch {
		case slices.Equal(call[:3], []string{"gh", "release", "view"}):
			return []byte("v1.2.3\n"), nil
		case slices.Equal(call[:3], []string{"gh", "release", "download"}):
			var dir string
			for i := range call[:len(call)-1] {
				if call[i] == "-D" {
					dir = call[i+1]
				}
			}
			asset := "spawnah-linux-" + runtime.GOARCH
			if err := os.WriteFile(filepath.Join(dir, asset), payload, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sum+"  "+asset+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, asset+".sigstore.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			return nil, nil
		case len(call) > 2 && call[0] == "gh" && call[1] == "attestation":
			return nil, nil
		case len(call) > 2 && call[0] == "cosign" && call[1] == "verify-blob":
			return nil, nil
		default:
			t.Fatalf("unexpected command: %q", call)
			return nil, nil
		}
	}
	installed := false
	e := env{
		stdout: &out, stderr: &out, run: runner, bin: "/usr/local/bin/spawnah",
		checkBin: func(string) error { return nil },
		installUpdate: func(source, target, checksum string) error {
			installed = target == "/usr/local/bin/spawnah" && checksum == sum
			got, err := os.ReadFile(source)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("installed bytes %q, %v", got, err)
			}
			return nil
		},
	}
	if code := cmdUpdate(e, nil); code != exitOK || !installed {
		t.Fatalf("code %d, installed %v, output %q", code, installed, out.String())
	}
	joined := fmt.Sprint(calls)
	for _, want := range []string{"--signer-workflow " + releaseWorkflow, "--source-ref refs/tags/v1.2.3", "--deny-self-hosted-runners", "--certificate-identity https://github.com/" + releaseWorkflow + "@refs/tags/v1.2.3"} {
		if !strings.Contains(joined, want) {
			t.Errorf("commands do not contain %q: %s", want, joined)
		}
	}
}

func TestChecksumsAndAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "spawnah")
	data := []byte("new binary")
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	if err := os.WriteFile(source, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	checksums := filepath.Join(dir, "SHA256SUMS")
	if err := os.WriteFile(checksums, []byte(sum+"  spawnah-linux-amd64\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := checksumFor(checksums, "spawnah-linux-amd64"); err != nil || got != sum {
		t.Fatalf("checksum %q, %v", got, err)
	}
	if err := replaceBinary(source, target, strings.Repeat("0", 64)); err == nil {
		t.Fatal("replacement with the wrong checksum succeeded")
	}
	if got, _ := os.ReadFile(target); string(got) != "old binary" {
		t.Fatalf("failed replacement changed target to %q", got)
	}
	if err := replaceBinary(source, target, sum); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, data) {
		t.Fatalf("replacement is %q", got)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("replacement mode %v", info.Mode())
	}
}
