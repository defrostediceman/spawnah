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
spawnah check                               # does this host have what spawnah needs?
spawnah plan       -f examples/lab.toml     # what would change
sudo spawnah up    -f examples/lab.toml     # make the host match the spec
spawnah status     -f examples/lab.toml     # state and addresses
sudo spawnah exec  -f examples/lab.toml -it web   # a shell in a VM or container
sudo spawnah down  -f examples/lab.toml     # stop everything, keep disks
sudo spawnah destroy -f examples/lab.toml   # remove everything, disks included
```

```
   ~ network.lan  update: subnet (restarts the network and what is on it)
   ~ vm.db        update: cpus, memory (restarts the VM, disk kept)
 -/+ vm.web       replace: disk (disk rebuilt, DATA ON IT IS LOST)

Plan: 2 to update, 1 to replace.
```

Also `refresh`, `start`, `stop`, `restart`, `ps`, `top`, `logs`, `stats`,
`inspect`, `cp` and `images`, named and behaving as podman's do.

## Install

```bash
just install    # builds in the pinned Go image, installs to /usr/local/bin
```

spawnah runs as root and its units call back into the binary, so it must live
where systemd may run it and only root can write.

## Documentation

| Page | What |
|---|---|
| [Using spawnah](docs/usage.md) | Every command, labels, status, JSON output |
| [Spec](docs/spec.md) | Every key of the TOML file |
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

Apache-2.0
