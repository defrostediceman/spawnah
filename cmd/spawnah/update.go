// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
)

const (
	releaseRepo   = "defrostediceman/spawnah"
	releaseIssuer = "https://token.actions.githubusercontent.com"
)

// releaseSigners are the workflows a release of tag may be signed by, as the certificate names
// them: the shared release workflow of defrostediceman/actions, only as called at @main, or for
// v0.9.1 and before this repository's own release.yml. The shared one signs every repository's
// releases: so a signature counts only with this repository and the tag as its source, checked
// as well.
func releaseSigners(tag string) []string {
	return []string{
		"https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main",
		"https://github.com/" + releaseRepo + "/.github/workflows/release.yml@refs/tags/" + tag,
	}
}

// verifyRelease checks the GitHub provenance and the Sigstore bundle of file, both from one of
// the signers, for this repository at the tag.
func verifyRelease(ctx context.Context, e env, file, bundle, tag string) error {
	var errs []error
	for _, signer := range releaseSigners(tag) {
		_, err := e.run(ctx, "gh", "attestation", "verify", file, "-R", releaseRepo,
			"--cert-identity", signer, "--cert-oidc-issuer", releaseIssuer,
			"--source-ref", "refs/tags/"+tag, "--deny-self-hosted-runners")
		if err != nil {
			errs = append(errs, fmt.Errorf("provenance from %s: %w", signer, err))
			continue
		}
		_, err = e.run(ctx, "cosign", "verify-blob", file, "--bundle", bundle,
			"--certificate-identity", signer, "--certificate-oidc-issuer", releaseIssuer,
			"--certificate-github-workflow-repository", releaseRepo,
			"--certificate-github-workflow-ref", "refs/tags/"+tag)
		if err != nil {
			errs = append(errs, fmt.Errorf("signature from %s: %w", signer, err))
			continue
		}
		return nil
	}
	return errors.Join(errs...)
}

var releaseTagRE = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)

func cmdUpdate(e env, args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	tag := fs.String("tag", "", "install this release instead of the latest")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if fs.NArg() != 0 {
		return e.fail(hint.New("update takes no arguments", "usage: spawnah update [--tag vMAJOR.MINOR.PATCH]"))
	}
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return e.fail(fmt.Errorf("no release binary for %s/%s", runtime.GOOS, runtime.GOARCH))
	}
	if *tag != "" && !releaseTagRE.MatchString(*tag) {
		return e.fail(fmt.Errorf("invalid release tag %q", *tag))
	}
	// /usr, but for /usr/local, is the package manager's, or a system
	// extension's, which is read-only
	if b := filepath.Clean(e.bin) + "/"; strings.HasPrefix(b, "/usr/") && !strings.HasPrefix(b, "/usr/local/") {
		return e.fail(hint.New(e.bin+" is in /usr, which update leaves to what put it there",
			"update it as it came: dnf upgrade spawnah, a newer system extension in /var/lib/extensions, or just install-release into /usr/local/bin"))
	}
	if e.installUpdate == nil {
		e.installUpdate = installUpdate
	}

	ctx := context.Background()
	selected := *tag
	if selected == "" {
		out, err := e.run(ctx, "gh", "release", "view", "-R", releaseRepo, "--json", "tagName", "--jq", ".tagName")
		if err != nil {
			return e.fail(hint.Wrap(err, "authenticate GitHub CLI with gh auth login, then run update again"))
		}
		selected = strings.TrimSpace(string(out))
	}
	if !releaseTagRE.MatchString(selected) {
		return e.fail(fmt.Errorf("GitHub returned invalid release tag %q", selected))
	}
	if selected == version {
		fmt.Fprintf(e.stdout, "spawnah %s is already installed\n", version)
		return exitOK
	}

	dir, err := os.MkdirTemp("", "spawnah-update-")
	if err != nil {
		return e.fail(fmt.Errorf("making update directory: %w", err))
	}
	defer os.RemoveAll(dir)
	asset := "spawnah-linux-" + runtime.GOARCH
	bundle := asset + ".sigstore.json"
	_, err = e.run(ctx, "gh", "release", "download", selected, "-R", releaseRepo, "-D", dir,
		"-p", asset, "-p", "SHA256SUMS", "-p", bundle)
	if err != nil {
		return e.fail(hint.Wrap(err, "the release must contain the binary, SHA256SUMS and its Sigstore bundle"))
	}
	binary := filepath.Join(dir, asset)
	want, err := checksumFor(filepath.Join(dir, "SHA256SUMS"), asset)
	if err != nil {
		return e.fail(err)
	}
	if got, err := fileSHA256(binary); err != nil || got != want {
		if err != nil {
			return e.fail(fmt.Errorf("checking downloaded binary: %w", err))
		}
		return e.fail(fmt.Errorf("downloaded binary checksum is %s, want %s", got, want))
	}
	if err := verifyRelease(ctx, e, binary, filepath.Join(dir, bundle), selected); err != nil {
		return e.fail(hint.Wrap(err, "the release could not be verified, so nothing was installed; gh and cosign must be in PATH"))
	}
	if err := e.checkBin(e.bin); err != nil {
		return e.fail(err)
	}
	if err := e.installUpdate(binary, e.bin, want); err != nil {
		return e.fail(fmt.Errorf("installing update: %w", err))
	}
	fmt.Fprintf(e.stdout, "updated spawnah from %s to %s\n", version, selected)
	return exitOK
}

func checksumFor(path, name string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // release file in a private temporary directory
	if err != nil {
		return "", fmt.Errorf("reading release checksums: %w", err)
	}
	defer f.Close()
	var found string
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("SHA256SUMS names %s more than once", name)
		}
		if len(fields[0]) != sha256.Size*2 {
			return "", fmt.Errorf("SHA256SUMS has an invalid checksum for %s", name)
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return "", fmt.Errorf("SHA256SUMS has an invalid checksum for %s", name)
		}
		found = strings.ToLower(fields[0])
	}
	if err := s.Err(); err != nil {
		return "", fmt.Errorf("reading release checksums: %w", err)
	}
	if found == "" {
		return "", fmt.Errorf("SHA256SUMS does not name %s", name)
	}
	return found, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // caller controls the expected path
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// installUpdate re-enters the current binary as root. The privileged half
// hashes the bytes it copies, so changing the user's temporary file cannot
// swap in something that was not verified.
func installUpdate(source, target, checksum string) error {
	if os.Geteuid() == 0 {
		return replaceBinary(source, target, checksum)
	}
	cmd := exec.Command("sudo", "--", target, "internal", "install-update", "--source", source, "--sha256", checksum) //nolint:gosec // fixed command and separately passed arguments
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func replaceBinary(source, target, checksum string) (retErr error) {
	if len(checksum) != sha256.Size*2 {
		return errors.New("invalid expected checksum")
	}
	if _, err := hex.DecodeString(checksum); err != nil {
		return errors.New("invalid expected checksum")
	}
	in, err := os.Open(source) //nolint:gosec // hash below authenticates the opened bytes
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("update is not a regular file")
	}
	out, err := os.CreateTemp(filepath.Dir(target), ".spawnah-update-")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer func() {
		if retErr != nil {
			_ = os.Remove(tmp)
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		_ = out.Close()
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(checksum) {
		_ = out.Close()
		return fmt.Errorf("copied binary checksum is %s, want %s", got, checksum)
	}
	if err := out.Chmod(0o755); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(target)) //nolint:gosec // fsync the known install directory
	if err == nil {
		err = d.Sync()
		_ = d.Close()
	}
	return err
}
