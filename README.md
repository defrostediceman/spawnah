# spawnah

Declarative virtual machines and virtual networks on Linux, built on
`systemd-vmspawn`.

Describe VMs and networks in one TOML file; `spawnah` makes the host match it.
There is no state file: everything spawnah creates is a systemd unit that
records what it is, and `plan` compares those with the spec.

Networking needs nothing from the host but the kernel. spawnah creates each
bridge over netlink, writes its NAT or isolation rules to an nftables table of
its own and serves DHCP itself, on a packet socket that a host firewall cannot
block.

Status: early development.

```bash
spawnah plan    -f examples/lab.toml   # show what would change
spawnah up      -f examples/lab.toml   # make the host match the spec
spawnah status  -f examples/lab.toml   # state and addresses
spawnah console -f examples/lab.toml web   # the VM's console
spawnah check                          # does this host have what spawnah needs?
spawnah down    -f examples/lab.toml   # stop everything, keep disks
spawnah destroy -f examples/lab.toml   # remove everything, disks included
```

```
   ~ network.lan  update: subnet (restarts the network and the vms on it)
 -/+ vm.web       replace: disk (disk rebuilt, DATA ON IT IS LOST)
   ~ vm.db        update: cpus, memory (restarts the vm, disk kept)

Plan: 2 to update, 1 to replace.
```

`plan` exits 0 when the host matches the spec, 2 when it does not and 1 on
error. Everything but `plan`, `status` and `check` needs root. `up` and
`destroy` ask before anything that loses data (replacing or deleting a VM's
disk) unless given `-y`, and change nothing if the question goes unanswered.
`up` refuses a spec that defines no resources while the project has some on
the host: removing everything is what `destroy` is for.

An error is one line for the cause and one `hint:` line for what to do. When a
command spawnah ran is what failed, `-v` adds that command's own output.

A VM's disk is built from a bootc image with `bootc install to-disk`, once per
image and size, and cloned for each VM. SSH keys and the hostname reach the
guest as systemd credentials at boot, so the disk itself is never edited.

`console` attaches your terminal to the VM's serial console. It needs no
network or SSH in the guest, only a serial getty, and shows the console's
recent output first, boot messages included. Ctrl-] detaches and leaves the VM
running. Only root on the host can reach a VM's console.

What you meet there is the image's own login prompt. An image with no account
you can log in to, such as a stock `fedora-bootc`, needs
`console_autologin = true` under `[vm.NAME.inject]`, which logs root in on the
console without a password.

A guest whose kernel panics normally halts, and the VM then stays running and
unreachable. `reboot_on_panic = true` under `[vm.NAME.inject]` makes the guest
reboot ten seconds after a panic instead.

See [`examples/lab.toml`](examples/lab.toml) for the spec.

## Guest images

- Match the guest's network card by MAC address or type, not by name. The name
  a card gets depends on how the VM is built, and an image that waits for one
  particular name gets no address.
- What `inject` passes in reaches the guest as systemd credentials, which
  anything running as root in the guest can read.
- `inject.hostname` only applies to an image with no hostname of its own: a
  static `/etc/hostname` in the image wins.
- A NAT network's traffic is forwarded by the host, so the host's firewall must
  allow forwarding from the network's bridge to the uplink. With firewalld a
  bridge in no zone is treated as the default zone, which works when the
  uplink is in that zone and the zone forwards within itself (the default).

## Requirements

- systemd with `systemd-vmspawn`, and the QEMU, UEFI firmware and `swtpm` it runs
- KVM
- podman, to pull images and run `bootc install`

`spawnah check` reports each of these as ok or failed.

The spawnah binary must be installed where systemd may execute it, such as
`/usr/local/bin`: its units call back into it.

## Limits

- A VM joins at most one network.
- For a VM on a network, the project and VM names together are at most 11
  characters.
- IPv4 only.
- A change to an image tag's contents is not noticed; the disk is rebuilt only
  when the image reference or disk size in the spec changes.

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
| `docs/vmspawn-notes.md` | `systemd-vmspawn` behaviour the design relies on |

## Development

`just ci` and `just build` need only `just`, `git` and rootless podman: Go runs
in the pinned golang image (`just go <cmd>`), so every machine and CI build
with the same Go.

```bash
just ci                  # what every PR must pass: lint, gosec, govulncheck, tests, race, reproducible build
just test-e2e            # needs sudo: a real bridge, firewall table and DHCP exchange on this host
just install             # build and install to /usr/local/bin (or `just install <dir>`)
just --list
```
