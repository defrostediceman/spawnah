# Development

`just ci` and `just build` need only `just`, `git` and rootless podman: Go runs
in the pinned golang image (`just go <cmd>`), so every machine and CI build
with the same Go.

```bash
just ci                  # what every PR must pass: lint, gosec, govulncheck, tests, race, reproducible build
just test-e2e            # needs sudo: a real bridge, firewall table and DHCP exchange on this host
just install             # build and install to /usr/local/bin (or `just install <dir>`)
just --list
```

Go, the modules and the Go tools are moved to their newest once a week by a
workflow that runs `just deps-bump-go`, then every check a PR gets, and opens
a PR with the result. The repository has to allow GitHub Actions to create
pull requests for that last step. A PR opened that way shows no checks of its
own, since GitHub starts none for it: they ran in the workflow, before it was
opened. Closing and reopening it runs them on the PR itself.

A release is made by pushing a tag `vMAJOR.MINOR.PATCH`, with an optional
prerelease part such as `v0.1.0-rc.1`, on a commit that is on `main`. A
workflow runs `just ci` and the end to end test, builds both binaries with
`just release-assets TAG`, stamped with the tag, and publishes them with
their sums as a GitHub release; a tag with a prerelease part makes a
prerelease. `just release-assets TAG DIR` builds the same files locally, into
a directory that is new or empty.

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
| `docs/vmspawn-notes.md` | `systemd-vmspawn` behaviour, as measured |
| `docs/roadmap.md` | Scope, what is planned and what was turned down |
