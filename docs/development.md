# Development

`just ci` and `just build` need only `just`, `git` and rootless podman: Go runs
in the pinned golang image (`just go <cmd>`), so every machine and CI build
with the same Go.

```bash
just ci                  # what every PR must pass: lint, gosec, govulncheck, tests, race, RPMs installed in a clean Fedora, reproducible binaries & RPMs
just test-e2e            # needs sudo: a real bridge, firewall table and DHCP exchange on this host
just install             # build and install to /usr/local/bin (or `just install <dir>`)
just --list
```

Dependabot opens a PR each week for newer Go modules, the Go tools in
`tools/go.mod`, the images pinned in `tools/Containerfile` (Go itself among
them) and the actions the workflows use.

A release is made from a signed annotated tag `vMAJOR.MINOR.PATCH`, with an
optional SemVer prerelease part such as `v0.1.0-rc.1`, on a commit that is on
`main`. The signing key must be registered with GitHub so that GitHub marks the
tag verified.

The Release PR workflow (release-please) keeps a PR titled
`chore(release): vX.Y.Z` open, rebuilt on each push to `main`. It picks the
version from the conventional commits since the last release (`fix` a patch,
`feat` a minor; before 1.0 a `!` or `BREAKING CHANGE` is a minor too) and adds
their entries to `CHANGELOG.md`. Its checks are started by that workflow, since
a PR pushed by a workflow starts none itself. Merging it tags nothing; the
maintainer then signs and pushes the tag of the merged release commit:

```bash
just release-tag
```

which is `git tag -s vX.Y.Z -m vX.Y.Z <release commit>` and a push. The Release
workflow checks the tag and its signature, runs `just ci` and the end to end
test, and runs Commitlint over every commit since the previous release. Once it
has published, it labels the release PR `autorelease: tagged` and runs Release
PR again, which opens the next one. A merged release PR left
`autorelease: pending` stops new ones opening; remove that label from a release
PR that will not be tagged. A prerelease tag can be made by hand
(`git tag -s v0.2.0-rc.1 -m v0.2.0-rc.1`); a final tag should come from the
release PR, or the changelog and manifest fall behind.

Both binaries are stamped with that SemVer tag
and commit SHA. The workflow publishes the binaries, an RPM for each
(`spawnah-VERSION-1.x86_64.rpm` and `.aarch64.rpm`, VERSION being the tag
without its `v`), `SHA256SUMS`, a GitHub
build-provenance attestation, and keyless Sigstore bundles. A tag with a
prerelease part makes a prerelease. Tests run in a job of their own; only the
job that builds may sign, and it hands the files to the one that publishes as
the image `ghcr.io/defrostediceman/spawnah-release:TAG`. `just release-assets TAG DIR` builds the
same files locally, into a directory that is new or empty.

Each PR runs `just release-dry-run`: the release's own recipes build, sign,
pack and unpack the files, and `just release-files` checks the result holds
exactly the files a release publishes. It signs with a throwaway key, offline
once it has fetched Sigstore's trust root, and the provenance is a placeholder; the GHCR hand-off and the upload do not
run, so nothing reaches Sigstore's public log, GHCR or GitHub's releases.

The completion scripts and the manual page the RPMs install, under
`packaging/`, are made from the commands' table in
`cmd/spawnah/completion.go` and the usage text. A test fails when they are
out of date; `go test ./cmd/spawnah -run TestPackagingFiles -update` writes
them again. Another test fails when a command parses a flag the table lacks.

After downloading a release, check its sums, GitHub provenance and public
Sigstore signature (replace the version in both places):

```bash
sha256sum -c SHA256SUMS
gh attestation verify spawnah-linux-amd64 -R defrostediceman/spawnah
cosign verify-blob spawnah-linux-amd64 \
  --bundle spawnah-linux-amd64.sigstore.json \
  --certificate-identity https://github.com/defrostediceman/spawnah/.github/workflows/release.yml@refs/tags/v0.1.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The GitHub and Sigstore signers use short-lived workflow OIDC identities; no
long-lived release-signing secret is stored in the repository.

`just install-release [TAG] [DIRECTORY]` performs those checks and installs only
after they pass. It runs `gh` and Cosign as the invoking user, then uses sudo
only for an atomic move into the install directory. `spawnah update [--tag
TAG]` applies the same policy to the running architecture and rechecks the
downloaded bytes in its small privileged installation step. Both pin this
repository, `.github/workflows/release.yml`, the selected tag and GitHub's
Actions OIDC issuer; neither accepts a caller-supplied repository or signer.

## Layout

| Path | What |
|---|---|
| `cmd/spawnah` | The CLI |
| `internal/config` | The TOML spec: parsing, defaults, validation |
| `internal/resource` | The resources a spec describes, their names and content hashes |
| `internal/host` | Finding spawnah's resources on this host |
| `internal/plan` | The difference between spec and host, as ordered actions |
| `internal/unit` | The systemd unit a resource is installed as |
| `internal/apply` | Carrying out a plan: units, disks, systemd |
| `internal/image` | Base disks from bootc images, cached and cloned |
| `internal/network` | A network's daemon: bridge, firewall rules and DHCP server |
| `internal/console` | A VM's console, held on a socket while it runs as a service |
| `internal/vmctl` | Clean power-off through `systemd-vmspawn`'s control socket |
| `internal/hint` | The "what to do about it" line of an error |
| `internal/api` | Checks the local API's interface, `api/io.spawnah.Project.varlink` |
| `docs/vmspawn-notes.md` | `systemd-vmspawn` behaviour, as measured |
| `docs/roadmap.md` | Scope, what is planned and what was turned down |
