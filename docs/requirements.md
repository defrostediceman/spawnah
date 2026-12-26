# Requirements & limits

## Requirements

spawnah runs as root only. It installs system units, builds disks, and makes
bridges, firewall rules and taps, and a VM runs as a system service. There is
no rootless mode.

- systemd 262 or later with `systemd-vmspawn` (Fedora 45 has it), and the QEMU, UEFI firmware and `swtpm` it runs
- KVM
- `ssh-keygen` (openssh-clients; Debian: openssh-client), which vmspawn runs at every start
- podman, to pull images and run `bootc install`; its `pull` must have `--policy` (6.1 is what is tested)
- For a VM with `display = "vnc"`, QEMU's graphics card, which Fedora packages
  apart from QEMU: `qemu-device-display-virtio-vga`, or
  `qemu-device-display-virtio-gpu-pci` on aarch64. The RPM recommends it, so
  `dnf` installs it unless weak dependencies are off. Without it such a VM does
  not start
- For an ephemeral VM on x86, QEMU's `pvpanic` device, which Fedora's QEMU
  has built in. With a QEMU built without it such a VM starts all the same,
  its journal says so, and it goes on running when its guest's kernel panics.
  A service `spawnah export` wrote for one does not start without it
- For a VM with `uki`, `virtiofsd`, through which vmspawn gives it its empty
  root file system. The RPM recommends it too, and without it such a VM does
  not start
- For a container with `address = "dhcp"`, systemd-networkd, installed. The host
  itself need not run it. `up` refuses such a container without it

`spawnah check` reports each of these but the graphics card, `pvpanic`,
`virtiofsd` and systemd-networkd as ok or failed, and the two others that only some VMs need (Secure Boot firmware
and `swtpm`) as ok or missing. Where firewalld runs, it also says which zone
each `nat` or `routed` network's bridge is in, and warns of one in none, whose
guests firewalld cuts off.

`check` fails on an older systemd, and `plan` and `up` refuse every VM's unit
there before anything is changed; `up` makes the rest.

Upgrade the host to systemd 262, and reboot, before upgrading spawnah from
0.1. A VM that spawnah 0.1 started on systemd 260 or earlier has no control
socket, and this spawnah cannot ask its guest to shut down: stopping it cuts
its power.

The spawnah binary must be installed where systemd may execute it and only
root can write, such as `/usr/local/bin`: its units call back into it as root.
`up` refuses to run from anywhere else.

## Limits

- A VM joins at most 16 of the spec's networks and one bridge of the host's.
- For an ephemeral VM, the project and VM names together are at most 32
  characters: both are in its sockets' paths, which hold 107 bytes.
- IPv4 only. IPv6 is turned off on spawnah's bridges. A bridge of the host's
  is left as the host has it.
- A VM's console passes on whatever the guest prints, terminal control
  sequences included.
- If something else removes a network's nftables rules (`nft flush ruleset`
  does), the network puts them back within about a second and says so in its
  journal. Until then the network has no rules: an isolated one is not
  isolated, a NAT one takes connections from outside, and a connection opened
  in that time can go on after it.
