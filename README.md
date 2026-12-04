# spawnah

Declarative virtual machines and virtual networks on Linux, built on
`systemd-vmspawn`.

Describe VMs and networks in one TOML file; `spawnah` makes the host match it.
There is no state file: everything spawnah creates is a systemd unit that
records what it is, and `plan` compares those with the spec.

Networking needs nothing from the host but the kernel. spawnah creates each
bridge over netlink, writes its NAT or isolation rules to an nftables table of
its own and serves DHCP itself. When firewalld is running it puts the bridge in
the `trusted` zone.

Status: early development. `plan` works; `up`, `down` and `destroy` do not exist yet.

```bash
spawnah plan -f examples/lab.toml
```

```
   + network.lan  create
   + vm.web       create

Plan: 2 to create.
```

`plan` exits 0 when the host matches the spec, 2 when it does not and 1 on error.

See [`examples/lab.toml`](examples/lab.toml) for the spec.

| Path | What |
|---|---|
| `cmd/spawnah` | The CLI |
| `internal/config` | The TOML spec: parsing, defaults, validation |
| `internal/resource` | The resources a spec describes, their names and content hashes |
| `internal/host` | Finding spawnah's resources on this host |
| `internal/plan` | The difference between spec and host, as ordered actions |
| `internal/unit` | The systemd unit a resource is installed as |
| `internal/network` | A network's daemon: bridge, firewall rules and DHCP server |
| `internal/vmctl` | Clean power-off through `systemd-vmspawn`'s control socket |
| `docs/vmspawn-notes.md` | `systemd-vmspawn` behaviour the design relies on |

## Development

`just ci` and `just build` need only `just`, `git` and rootless podman: Go runs
in the pinned golang image (`just go <cmd>`), so every machine and CI build
with the same Go.

```bash
just ci                  # what every PR must pass: lint, gosec, govulncheck, tests, race, reproducible build
just test-e2e            # needs sudo: a real bridge, firewall table and DHCP exchange on this host
just spawnah plan -f examples/lab.toml
just --list
```
