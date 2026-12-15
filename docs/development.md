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
them) and the outside actions the workflows pin. The shared actions of
`defrostediceman/actions` are used at `main`, so they need no update here.

`just act` runs a workflow under act on this host, as CI would, by default every
job of `pr.yml` (`just act list` names them): see `defrostediceman/actions`.

Releases are made by the workflows, with nothing to merge, approve or tag by
hand. On each push to `main`, the Tag workflow picks the next version from the
conventional commits since the last release, with the shared `release-tag`
action: `fix`,
`perf`, `revert` and GitHub's `Revert "…"` a patch, `feat` a minor, and a `!` or `BREAKING CHANGE` a
major, or before 1.0 a minor. Other types release nothing. It tags that commit
`vMAJOR.MINOR.PATCH` and starts the Release workflow on the tag. Release checks
that the tag is annotated, names its commit and is on `main` (the shared
`verify-tag` action), runs `just ci`
and the end to end test, and runs Commitlint over every commit since the
previous release, before it builds and publishes. The release notes are
GitHub's, from the merged PRs.

A release whose run failed, such as when Sigstore is down, is finished by
re-running the run's failed jobs; a tag whose Release never started, by
re-running Tag. The next push to `main` counts from the last tag either way.
Only the highest version is marked GitHub's latest release, whichever
publishes last. A prerelease is a tag pushed
by hand, `git tag -a v0.2.0-rc.1 -m v0.2.0-rc.1 && git push origin v0.2.0-rc.1`,
which Release publishes as it would one of its own.

Both binaries are stamped with that SemVer tag
and commit SHA. The workflow publishes the binaries, an RPM for each
(`spawnah-VERSION-1.x86_64.rpm` and `.aarch64.rpm`, VERSION being the tag
without its `v`), `SHA256SUMS`, a GitHub
build-provenance attestation, and keyless Sigstore bundles. The RPMs are also
signed with defrostediceman's shared post-quantum RPM key by
`defrostediceman/actions/rpm-sign`, before the sums and the Sigstore signatures
are made over them; the key is the `RPM_SIGNING_KEY` secret of the repository's
`release` environment, which only `v*` tags may use, and the signing fails unless
it is the private half of the published key. A tag with a
prerelease part makes a prerelease. Tests run in a job of their own; only the
job that builds may sign, and it hands the files to the one that publishes as
the image `ghcr.io/defrostediceman/spawnah-release:TAG`. `just release-assets TAG DIR` builds the
binaries and unsigned RPMs locally, into a directory that is new or empty, and
`just release-sums DIR` writes their `SHA256SUMS`. The binaries match a release's;
the RPMs do not, since a release's are signed and each signature differs.

Each PR runs `just release-assets`, signs the RPMs with a key made for the run
through `rpm-sign`, then `just release-dry-run DIR`: the release's own recipes
sum, sign, pack and unpack the files, and `just release-files` checks the result
holds exactly the files a release publishes. It signs with a throwaway key, offline
once it has fetched Sigstore's trust root, and the provenance is a placeholder; the GHCR hand-off and the upload do not
run, so nothing reaches Sigstore's public log, GHCR or GitHub's releases.
`just release-dry-run` with no directory builds its own, with unsigned RPMs.

The completion scripts and the manual page the RPMs install, under
`packaging/`, are made from the commands' table in
`cmd/spawnah/completion.go` and the usage text. A test fails when they are
out of date; `go test ./cmd/spawnah -run TestPackagingFiles -update` writes
them again. Another test fails when a command parses a flag the table lacks.

After downloading a release, check its sums, GitHub provenance and public
Sigstore signature (replace the version in each place):

```bash
sha256sum -c SHA256SUMS
gh attestation verify spawnah-linux-amd64 -R defrostediceman/spawnah \
  --cert-identity https://github.com/defrostediceman/spawnah/.github/workflows/release.yml@refs/tags/v0.7.0 \
  --cert-oidc-issuer https://token.actions.githubusercontent.com \
  --source-ref refs/tags/v0.7.0
cosign verify-blob spawnah-linux-amd64 \
  --bundle spawnah-linux-amd64.sigstore.json \
  --certificate-identity https://github.com/defrostediceman/spawnah/.github/workflows/release.yml@refs/tags/v0.7.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-github-workflow-repository defrostediceman/spawnah \
  --certificate-github-workflow-ref refs/tags/v0.7.0
```

Releases will move to the shared release workflow of `defrostediceman/actions`,
which signs every repository's releases. For a release signed by it, the identity
in both commands is
`https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main`,
and the repository and tag checks are what tie it to spawnah.

The GitHub and Sigstore signers use short-lived workflow OIDC identities; no
long-lived release-signing secret is stored in the repository.

`just install-release [TAG] [DIRECTORY]` performs those checks and installs only
after they pass. It runs `gh` and Cosign as the invoking user, then uses sudo
only for an atomic move into the install directory. `spawnah update [--tag
TAG]` applies the same policy to the running architecture and rechecks the
downloaded bytes in its small privileged installation step. Both accept either
signer, and only with this repository and the selected tag as the source and
GitHub's Actions OIDC issuer; neither accepts a caller-supplied repository or
signer. A spawnah older than the first release that accepts both cannot verify
releases from the shared workflow: install that release first, or reinstall
with `just install-release`.

## Layout

| Path | What |
|---|---|
| `cmd/spawnah` | The CLI |
| `justfile`, `just/` | The recipes, a file an area. The root file runs alone too, for the README's one-line install |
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
