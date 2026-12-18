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
	calls, out, installed := runUpdate(t, func([]string) error { return nil })
	if !installed {
		t.Fatalf("not installed: %s", out)
	}
	joined := fmt.Sprint(calls)
	shared := "https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main"
	for _, want := range []string{"-R " + releaseRepo, "--cert-identity " + shared, "--source-ref refs/tags/v1.2.3",
		"--deny-self-hosted-runners", "--certificate-identity " + shared,
		"--certificate-github-workflow-repository " + releaseRepo, "--certificate-github-workflow-ref refs/tags/v1.2.3"} {
		if !strings.Contains(joined, want) {
			t.Errorf("commands do not contain %q: %s", want, joined)
		}
	}
}

// A release signed by this repository's own release workflow, as every one before the shared
// workflow, still installs; one that neither signed does not.
func TestUpdateSigners(t *testing.T) {
	own := "https://github.com/" + releaseRepo + "/.github/workflows/release.yml@refs/tags/v1.2.3"
	signedBy := func(signer string) func([]string) error {
		return func(call []string) error {
			if !slices.Contains(call, signer) {
				return fmt.Errorf("not signed by that")
			}
			return nil
		}
	}
	if _, out, installed := runUpdate(t, signedBy(own)); !installed {
		t.Errorf("a release from %s was not installed: %s", own, out)
	}
	other := "https://github.com/defrostediceman/crampon/.github/workflows/release.yml@refs/tags/v1.2.3"
	if _, out, installed := runUpdate(t, signedBy(other)); installed || !strings.Contains(out, "could not be verified") {
		t.Errorf("a release from %s was installed, or not said: %s", other, out)
	}
	// both checks must pass for the one signer
	provenanceOnly := func(call []string) error {
		if call[0] == "cosign" {
			return fmt.Errorf("bad signature")
		}
		return nil
	}
	if _, out, installed := runUpdate(t, provenanceOnly); installed {
		t.Errorf("installed with no good signature: %s", out)
	}
	// provenance from one signer and a signature from the other is neither
	shared := releaseSigners("v1.2.3")[0]
	mixed := func(call []string) error {
		if (call[0] == "gh") == slices.Contains(call, shared) {
			return nil
		}
		return fmt.Errorf("not signed by that")
	}
	if _, out, installed := runUpdate(t, mixed); installed {
		t.Errorf("installed with provenance and signature from different signers: %s", out)
	}
}

// runUpdate runs update against a fake release v1.2.3, verify answering each gh attestation and
// cosign call.
func runUpdate(t *testing.T, verify func(call []string) error) (calls [][]string, output string, installed bool) {
	t.Helper()
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("release binaries are for Linux amd64 and arm64")
	}
	var out bytes.Buffer
	payload := []byte("verified release binary")
	sum := fmt.Sprintf("%x", sha256.Sum256(payload))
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
		case len(call) > 2 && call[0] == "gh" && call[1] == "attestation",
			len(call) > 2 && call[0] == "cosign" && call[1] == "verify-blob":
			return nil, verify(call)
		default:
			t.Fatalf("unexpected command: %q", call)
			return nil, nil
		}
	}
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
	code := cmdUpdate(e, nil)
	if installed != (code == exitOK) {
		t.Fatalf("code %d, installed %v, output %q", code, installed, out.String())
	}
	return calls, out.String(), installed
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

// An RPM's or a system extension's spawnah, in /usr but not /usr/local, is
// updated as it came: update downloads and changes nothing.
func TestUpdateLeavesUsrAlone(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("release binaries are for Linux amd64 and arm64")
	}
	for _, bin := range []string{"/usr/bin/spawnah", "/usr//sbin/../bin/spawnah"} {
		var out bytes.Buffer
		e := env{
			stdout: &out, stderr: &out, bin: bin,
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				t.Fatalf("%s: ran %s %q", bin, name, args)
				return nil, nil
			},
			checkBin:      func(string) error { return nil },
			installUpdate: func(string, string, string) error { t.Fatalf("%s: installed", bin); return nil },
		}
		if code := cmdUpdate(e, nil); code != exitError || !strings.Contains(out.String(), "dnf upgrade spawnah") {
			t.Errorf("%s: code %d, output %q", bin, code, out.String())
		}
	}
}
