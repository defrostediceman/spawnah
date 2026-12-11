# Requirements & limits

## Requirements

spawnah runs as root only. It installs system units, builds disks, and makes
bridges, firewall rules and taps, and a VM runs as a system service. There is
no rootless mode.

- systemd with `systemd-vmspawn`, and the QEMU, UEFI firmware and `swtpm` it runs
- KVM
- `ssh-keygen` (openssh-clients; Debian: openssh-client), which vmspawn runs at every start
- podman, to pull images and run `bootc install`; its `pull` must have `--policy` (6.1 is what is tested)

`spawnah check` reports each of these as ok or failed, and the two that only
some VMs need (Secure Boot firmware and `swtpm`) as ok or missing. Where
firewalld runs, it also says which zone each `nat` or `routed` network's
bridge is in, and warns of one in none, whose guests firewalld cuts off.

What a VM can be depends on the options this host's `systemd-vmspawn` has,
which spawnah reads from its `--help`. `check` lists each kind of VM as ok or
missing, with the systemd release that brings it:

| VMs | Need | systemd | Before that |
|---|---|---|---|
| Any | `--keep-unit` | 258 | Refused |
| UEFI, the default | `--efi-nvram-state` | 261 | Run, but firmware variables are not kept from one start to the next |
| BIOS | `--firmware=bios` | 261 | Run on SeaBIOS (`seabios-bin`), which spawnah describes to vmspawn as firmware |
| Ephemeral | `--ephemeral` | 260 | Run with QEMU's `-snapshot`, as systemd 260's `--ephemeral` does |
| With a data disk | `--bind-volume` | 261 | Attached by spawnah through QEMU, as `--bind-volume` attaches it |
| With Secure Boot | `--firmware-features` | 261 | Run on the first firmware the host describes with vendor keys enrolled, from fresh variables at every start |
| Any, shut down cleanly when stopped | A control socket | 261 | Asked through QEMU's monitor, on a socket spawnah has it serve |
| With Secure Boot and your own keys | `--efi-nvram-template` | 261 | Refused |

The choice is made each time a VM starts, so a host whose systemd is upgraded
uses the newer options at the next start, with no change to the VM's unit.

Before systemd 261, a VM that spawnah 0.1.3 or older started has no socket to
be asked to shut down on, and stopping it cuts its power: run `poweroff` in
the guest instead, once, and start it again.

`check` fails when neither UEFI nor BIOS VMs can run. `--help` does not always
list `--firmware`'s values; where it does not, BIOS is judged by the release.
`plan` and `up` name a VM that needs an option this host lacks before anything
is changed, and `up` makes the rest.

The spawnah binary must be installed where systemd may execute it and only
root can write, such as `/usr/local/bin`: its units call back into it as root.
`up` refuses to run from anywhere else.

## Limits

- A VM joins at most 16 of the spec's networks and one bridge of the host's.
- For a VM with a network card, the project and VM names together are at most 11
  characters.
- IPv4 only. IPv6 is turned off on spawnah's bridges. A bridge of the host's
  is left as the host has it.
- A VM's console passes on whatever the guest prints, terminal control
  sequences included.
- If something else removes a network's nftables rules (`nft flush ruleset`
  does), the network puts them back within about a second and says so in its
  journal. Until then the network has no rules: an isolated one is not
  isolated, a NAT one takes connections from outside, and a connection opened
  in that time can go on after it.
