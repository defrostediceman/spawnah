# spawnah

Declarative VMs, containers and virtual networks on Linux, built on
`systemd-vmspawn` and `systemd-nspawn`.

Describe them in one TOML file; `spawnah` makes the host match it. There is
no state file: everything spawnah creates is a systemd unit that records what
it is, and `plan` compares those with the spec.

Networking needs nothing from the host but the kernel: bridges over netlink,
an nftables table of spawnah's own and a built-in DHCP server.

Status: early development.

## Quick start

```bash
spawnah check                                  # does this host have what spawnah needs?
spawnah plan         -f examples/lab.toml        # what would change
sudo spawnah up      -f examples/lab.toml        # make the host match the spec
spawnah status       -f examples/lab.toml        # state and addresses
sudo spawnah exec    -f examples/lab.toml -it web  # a shell in the VM
sudo spawnah down    -f examples/lab.toml        # stop everything, keep disks
sudo spawnah destroy -f examples/lab.toml        # remove everything, disks included
```

```
   ~ network.lan  update: subnet (restarts the network and what is on it)
 -/+ vm.web       replace: disk (disk rebuilt, DATA ON IT IS LOST)

Plan: 1 to update, 1 to replace.
```

Also `refresh`, for ephemeral VMs whose image has moved, `images`, the cached
disks, and `start`, `stop`, `restart`, `ps`, `top`, `logs`, `stats`, `inspect`
and `cp`, which behave as podman's do.

## Install

```bash
just install                        # build in the pinned Go image, install to /usr/local/bin
just install /var/opt/spawnah/bin   # where /usr/local is read-only
```

spawnah's units run the binary as root, so it must live where systemd may run
it and only root can write.

## Documentation

| Page | What |
|---|---|
| [Using spawnah](docs/usage.md) | Every command, labels, status, JSON output |
| [Spec](docs/spec.md) | Every VM and network key of the TOML file |
| [VMs](docs/vms.md) | Console, exec, Secure Boot, ephemeral VMs, data disks, guest images |
| [Containers](docs/containers.md) | OCI images under `systemd-nspawn` |
| [Networks](docs/networks.md) | NAT, routed and isolated networks, several cards |
| [Images](docs/images.md) | bootc images, the disk cache, templates of your own |
| [Credentials, files & secrets](docs/credentials.md) | What reaches the guest, and how |
| [Requirements & limits](docs/requirements.md) | What the host needs |
| [Development](docs/development.md) | `just`, CI, releases, code layout |
| [Roadmap](docs/roadmap.md) | Scope, plans and what was turned down |
| [vmspawn notes](docs/vmspawn-notes.md) | `systemd-vmspawn` behaviour, as measured |

## Licence

Apache-2.0, see [LICENSE](LICENSE).
