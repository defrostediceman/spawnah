# spawnah

Declarative virtual machines, containers and virtual networks on Linux,
built on `systemd-vmspawn` and `systemd-nspawn`.

Describe VMs and networks in one TOML file; `spawnah` makes the host match it.
There is no state file: everything spawnah creates is a systemd unit that
records what it is, and `plan` compares those with the spec.

Networking needs nothing from the host but the kernel. spawnah creates each
bridge over netlink. Its NAT or isolation rules go in an nftables table of its
own. It serves DHCP itself, on a packet socket that a host firewall cannot
block.

Status: early development.

```bash
spawnah plan    -f examples/lab.toml   # show what would change
spawnah up      -f examples/lab.toml   # make the host match the spec
spawnah refresh -f examples/lab.toml   # only: new disks for ephemeral VMs whose image has moved
spawnah status  -f examples/lab.toml   # state and addresses
spawnah ps      -f spawnah.toml            # what is up; "ps caddy" or "top caddy": the processes in a VM or container
spawnah exec    -f spawnah.toml -it caddy  # a shell in a VM or container; or a command after its name
spawnah logs    -f spawnah.toml -F caddy   # what it printed, and goes on printing
spawnah stats   -f spawnah.toml            # processor, memory and disk each one uses, refreshed
spawnah inspect -f spawnah.toml caddy      # all spawnah knows of it, as JSON
spawnah cp      -f spawnah.toml Caddyfile caddy:/etc/caddy/  # a file or directory, either way
spawnah stop    -f spawnah.toml caddy      # stop one, until "start caddy" or up; also start and restart
spawnah check                          # does this host have what spawnah needs?
spawnah images                         # the disks kept for making VMs; "images prune" and "images rm" remove them
spawnah down    -f examples/lab.toml   # stop everything, keep disks
spawnah destroy -f examples/lab.toml   # remove everything, disks included
```

```
   ~ network.lan  update: subnet (restarts the network and what is on it)
   ~ vm.db        update: cpus, memory (restarts the VM, disk kept)
 -/+ vm.web       replace: disk (disk rebuilt, DATA ON IT IS LOST)

Plan: 2 to update, 1 to replace.
```

`plan` exits 0 when the host matches the spec, 2 when it does not and 1 on
error. Everything but `plan`, `status`, `stats`, `inspect` and `check` needs root. `up` and
`destroy` ask before anything that loses data (replacing or deleting a VM's
disk) unless given `-y`, and change nothing if the question goes unanswered.
Asked or not, they say how many VMs lose their disks and which.
`up` refuses a spec that defines no resources while the project has some on
the host: removing everything is what `destroy` is for. A VM that cannot be
made or started does not keep `up` from the VMs after it: they are done, the
failures are named at the end and `up` exits 1. No network is removed in a
run where a VM failed, since that VM may still be on it. A network that
fails, or a VM that cannot be deleted, stops `up` there. What can be seen to
be wrong before anything is changed, such as a credential file that is not
there, stops `up` before it starts.

A unit that was changed by hand since spawnah wrote it is no longer what the
spec asks for: the plan shows it as an update, and `up` writes it again and
restarts what it runs. One that was kept from starting at boot with
`systemctl disable` shows as `enable`, and `up` enables it without a restart.
Units written by an older spawnah are not checked until they are next
written.

`stop`, `start` and `restart`, each with the names of VMs and containers,
act on those alone, as podman's commands of those names do. `stop web` is
`down` for `web`: it stays stopped, at boot too and through `refresh`, until
`start web` or `up` starts it, and the plan shows it as one to start unless
it has `autostart = false`. `start` and `restart` have it, and the networks
it is on, start at boot again, unless it has `autostart = false`; `restart`
starts one that is stopped. A VM held back for being in trouble is not made
to wait (see `healthy_status`). Each runs its unit as `up` last wrote it, and
none builds anything: a VM or container that `up` has not made yet, or
whose disk or unpacked image has gone, is refused. One that fails does not
keep the others named from being done, and the failures are named at the
end. Restarting an ephemeral VM gives it a new root.

`stats` shows what each VM and container that is up uses, or those named,
as `podman stats` does: processor (100% is one processor kept busy), memory
against its limit, disk read and written, and a container's processes. It is
redrawn every two seconds until Ctrl-C; `--no-stream` shows it once, and
`--json` prints it once for a program. Without names, one that starts while
it runs is shown from the next refresh; with `-l`, only those with the
labels. The figures are the host's, for the unit: a VM's memory is the guest
memory it has touched, the emulator's own and what the host caches of its
disk, so it can go past the VM's `memory` it is shown against; its disk
figures are what reached the host's disks, so reads the host had in its
cache do not count. A container with no `memory` is measured against the
host's. Network traffic is not shown.

`inspect`, with the names of VMs, containers or networks, prints all spawnah
knows of each as a JSON list, as `podman inspect` does. A name is a VM or
container before a network of the same name; `network.lan` or `vm.web`
says which, and finds one the spec no longer has too. One it cannot find is
said, and the others are shown. For each: what `status` shows
of it, its unit and unit file, its machine name, whether it starts at boot,
whether its unit was edited by hand, the image digest and the cached disk or
unpacked image it came from, a VM's disk, and `spec`, what `up` last made it
from. That is what it runs as now, which a spec edited since may no longer
ask for: `plan` shows the difference. `--format` prints each through a Go
template over the same names, in lower case:

```
spawnah inspect --format '{{.state}} {{.address}} {{.spec.memory}}' web
```

Every name is there, empty if it has nothing; one under `spec` that is not
set prints `<no value>`, as does all of `spec` for a unit an older spawnah
wrote. Run as root, `notes` also says when a VM's disk or a container's
unpacked image has gone.

`plan --json` and `status --json` print the same as JSON, for a program to
read. A plan has `actions`, each with its `id`, `kind`, `name`, `op`
(`create`, `update`, `replace`, `refresh`, `delete` or `start`), the
`changes` behind it if any, and whether it `loses_data`; and
`unchecked_images`, how many images could not be looked up; and with `-l`,
`held_back`, how many changes it left out. A status has the
`project` and its `resources`, each with its `id`, `kind`, `name` and `state`,
and where there is one its `restarts`, `address`, `mac`, `subnet` and `notes`:
a running VM with no `address` has no lease yet. Notes about a plan still go
to stderr.

### Picking out VMs with labels

`-l key=value` limits `plan`, `up`, `refresh`, `down`, `destroy` and `status`
to the VMs with that label, under `vm.NAME.labels`, and the networks they are
on. Given more than once, a VM needs all of them.

```toml
[vm.runner1]
image  = "quay.io/example/runner:1"
labels = { role = "ci" }
```

```sh
spawnah up -l role=ci         # only the CI VMs
spawnah destroy -l role=ci    # only those, disks and all; never a network
```

- Nothing outside what is picked out is deleted, stopped or changed. A VM
  taken out of the spec is not picked out by any label, so only a run
  without `-l` deletes it.
- A network the picked VMs are on is made or started if it has to be, and
  otherwise left as it is: a change to it restarts every VM on it. The plan
  says what it left out, and does not then say the host matches the spec.
- `-l` that is not `key=value`, or that picks out no VM, is refused.
- Labels change nothing about a VM: adding or changing one restarts nothing.

### VMs started by hand

`autostart = false` keeps a VM from being started at boot or by `up`. `up`
still makes it, rebuilds it and puts its unit right, and a VM of that kind
that is stopped is not a change in the plan. Start and stop it with
`spawnah start NAME` and `spawnah stop NAME`, or `systemctl` on its unit
(`spawnah-PROJECT-vm-NAME.service`). A change to one that is running
restarts it, as for any VM; one that is stopped stays stopped.

`status` shows each resource's state, how many times systemd has restarted it
since it was last started by `up` or by hand, and its address. For an
ephemeral VM the restarts are mostly its guest powering off. Under the table
it says what is wrong with a VM that has credential commands and is not up.
As root, since when it has been in trouble and what last went wrong:

```
vm.run1 has been in trouble since 2026-12-05 11:26:19 (credential runner.token: /usr/local/bin/mint-token: took longer than 30s); it is tried again, more slowly the longer this lasts
```

As another user, only what systemd remembers: a command whose last run
failed, until systemd next reloads its units, and after that a pointer to the
VM's journal.

```
RESOURCE  STATE       RESTARTS  ADDRESS
vm.run1   activating  12        -

vm.run1: the command for credential runner.token failed (exit status 1) at Sat 2026-12-05 11:09:08 GMT; see why with: journalctl -e -u spawnah-lab-vm-run1.service
```

An error is one line for the cause and one `hint:` line for what to do. When a
command spawnah ran is what failed, `-v` adds that command's own output.

A VM's disk is built from a bootc image with `bootc install to-disk`, once per
image and size, and cloned for each VM. SSH keys and the hostname reach the
guest as systemd credentials at boot, so the disk itself is never edited.

`spawnah exec --console web` attaches your terminal to the VM's serial
console; `exec` with no command does too, for a guest that does not answer
SSH (see below). It needs no network or SSH in the guest, only a serial
getty, and shows the console's recent output first, boot messages included:
it is how to reach a guest that does not boot as far as SSH. Ctrl-] detaches
and leaves the VM running; `--escape '^A'` makes it another key, for a
terminal that keeps Ctrl-] to itself. Ctrl-] is never sent on to the guest,
whichever key detaches. Only root on the host can reach a VM's console.
`spawnah console web`, as it was, still works, and says what to use.

What you meet there is the image's own login prompt. An image with no account
you can log in to, such as a stock `fedora-bootc`, needs
`console_autologin = true` under `[vm.NAME.inject]`, which logs root in on the
console without a password.

The console shows what it printed lately and no more. With
`log_console = true` on a VM, everything it prints is also kept in the host's
journal under the VM's unit, a line at a time and without the terminal's
control sequences:

```
journalctl -u spawnah-PROJECT-vm-NAME -g '^console: '
```

That is where to read a boot that failed, after the VM has been restarted,
replaced or destroyed. Anyone who may read the host's journal may read it, so
it is off unless asked for: a guest that prints a secret on its console
prints it there. Turning it on or off restarts the VM.

A guest cannot flood the journal with it: after a burst of a few thousand
lines, 200 a second are kept and the rest are dropped, with a line saying how
many. A line the guest does not end is passed on after a second, or in
pieces if it grows long.

`exec` runs a command in a running VM, or a shell, as it does in a
container: `sudo spawnah exec web systemctl status`, `sudo spawnah exec -it
web`. It runs as root, or as `-u 1000` or `-u 1000:1000`, and ends with the
command's exit status; `-i` and `-t` are as for a container. It goes over SSH
on the VM's vsock, so it needs no network: `systemd-vmspawn` makes a key for
each run of the VM and hands the guest its public half, and a guest with
systemd 256 or later and an SSH server listens there by itself. `sudo
spawnah ps web` runs the guest's own `ps` that way.

A guest that does not answer SSH there, because it has not booted that far
or does not listen, gets its console instead, with a line on standard error
saying so: a shell is the console, attached, and a command is typed at it.
A stock Fedora 45 guest does not listen: its SELinux policy stops systemd
listening on a vsock, and sshd reading the key it is handed. An image that
allows it, with a small policy module, has `exec` over SSH.

A command is only typed at the console where a root shell is waiting at its
prompt, which `console_autologin = true` gives: not into a login prompt, an
editor, another user's shell or a half-typed line. It goes in encoded, so
that any argument reaches it as given, runs with no input and no pager, and
only one runs at a time. Its errors come with its output on standard output,
Ctrl-C reaches it, and someone attached to the console sees it run. `-i`,
`-t` and `-u` with no command need SSH.

A guest whose kernel panics normally halts, and the VM then stays running and
unreachable. `reboot_on_panic = true` under `[vm.NAME.inject]` makes the guest
reboot ten seconds after a panic instead.

A guest has a watchdog, `iTCO_wdt` at `/dev/watchdog0`, which resets the VM
when the guest stops feeding it: twice its timeout later, a minute by
default. Nothing uses it unless the guest does, with `RuntimeWatchdogSec` in
its systemd configuration for instance. A reset is a reboot inside the VM: the
host's unit does not restart.

A guest's CPU is the host's own model, with its virtualization extensions,
and where the host's KVM allows nesting the guest has `/dev/kvm`: a VM can
run VMs.

## Spec

[`examples/lab.toml`](examples/lab.toml) is an example. Every key:

| Key | Default | What |
|---|---|---|
| `project` | required | Scopes everything the spec creates. Letters and digits, starting with a letter |
| `auth_file` | none | A registry login file for pulling private images. See images, below |
| `network.NAME.mode` | `nat` | `nat`: guests reach the outside through the host, as the host. `routed`: the same with their own addresses, and the outside reaches them. `isolated`: guests reach nothing but each other, and only the host reaches them |
| `network.NAME.isolate_guests` | `false` | The VMs on the network cannot reach each other, only the host and what the mode allows beyond it |
| `network.NAME.subnet` | required | An IPv4 network from /16 to /29. The host takes the first address |
| `vm.NAME.image` | required, or `disk_from` | A bootc container image |
| `vm.NAME.disk_from` | none | A disk file, raw or qcow2, that the VM's disk is a copy of, in place of an image. See disks from elsewhere, below |
| `vm.NAME.cpus` | `1` | |
| `vm.NAME.memory` | `2G` | At least 256M |
| `vm.NAME.disk` | `10G` | At least 4G |
| `vm.NAME.bridge` | none | A bridge the host already has. See networks, below |
| `vm.NAME.networks` | none | Up to 16 networks from the spec, a network card on each. See several network cards, below |
| `vm.NAME.restart` | `on-failure` | When systemd starts the VM again after it stops by itself: `on-failure`, `always` (a guest that powers off is started again) or `never`. Not for an ephemeral VM, which is always started again. `systemctl stop` stops a VM whatever this says, and `up` starts one that is down unless it has `autostart = false`. Changing it restarts the VM |
| `vm.NAME.autostart` | `true` | `false`: not started at boot or by `up`, only by hand. See VMs started by hand, above |
| `vm.NAME.labels` | none | Labels, such as `{ role = "ci" }`, for picking VMs out with `-l`. See picking out VMs with labels, above |
| `vm.NAME.depends_on` | none | VMs of the spec whose units start before this one's, at boot and at `up`, and stop after it when the host shuts down. It orders the units only: it does not wait for a guest to be ready, or start a VM that was stopped by hand. A VM waits while one it names is still starting, which for one whose starts are slowed can be minutes, and starts whether or not that one then fails. Changing the list restarts the VM |
| `vm.NAME.mac` | derived from the names | The first network card's MAC address. The same on every start either way |
| `vm.NAME.ip` | from the pool | An address on the VM's first network that is kept for it. Not for a VM whose only card is on `bridge` |
| `vm.NAME.log_console` | `false` | Keep what the VM prints on its console in the host's journal. See the console, above |
| `vm.NAME.tpm` | `false` | A virtual TPM whose state is kept with the disk |
| `vm.NAME.firmware` | `uefi` | `uefi` or `bios`. A BIOS has no Secure Boot. Changing it restarts the VM on the disk it has, so the image must boot either way: a stock fedora-bootc disk does |
| `vm.NAME.secure_boot` | `false` | Boot with Secure Boot enforced, using the firmware's vendor keys |
| `vm.NAME.secure_boot_vars` | none | A file of firmware variables holding your own Secure Boot keys, in place of the vendor's. See Secure Boot, below |
| `vm.NAME.ephemeral` | `false` | What the guest writes is thrown away at every stop. See ephemeral VMs, below |
| `vm.NAME.max_uptime` | none | The longest an ephemeral VM runs from one start, such as `7h`; at least `1m`. See ephemeral VMs, below |
| `vm.NAME.healthy_status` | none | What an ephemeral VM's guest reports when it is in working order. See ephemeral VMs, below |
| `vm.NAME.data` | none | The size of a second, persistent disk, at least 64M. See data disks, below |
| `vm.NAME.install.filesystem` | `xfs` | The root filesystem: `xfs`, `ext4` or `btrfs` |
| `vm.NAME.install.bootloader` | bootc's choice | `grub` or `systemd`. Naming either is a different disk from leaving it out |
| `vm.NAME.install.composefs` | `false` | Install with bootc's composefs backend |
| `vm.NAME.install.kernel_args` | none | Arguments added to the kernel's command line, one per entry, in this order. Reordering them is a different disk |
| `vm.NAME.inject.hostname` | none | |
| `vm.NAME.inject.root_ssh_keys` | none | Public keys, or paths to files of them |
| `vm.NAME.inject.console_autologin` | `false` | See the console, above |
| `vm.NAME.inject.reboot_on_panic` | `false` | See above |
| `vm.NAME.inject.credential_commands` | none | A table of systemd credential names and the host commands that print their values, run before every start. See credentials, below |
| `vm.NAME.inject.credential_env` | none | A table of environment variables for the VM's credential commands. See credentials, below |
| `vm.NAME.inject.secrets` | none | A table of names and files encrypted with `systemd-creds`, decrypted in memory for the VM's credential commands. See secrets, below |
| `vm.NAME.inject.credentials` | none | A table of systemd credential names and the host files that hold their values. See credentials, below |
| `vm.NAME.inject.files` | none | A table of paths in the guest and the host files written there at every boot. See files, below |

## Networks

- On a `nat` network guests can open connections to the outside and to the
  host. Nothing outside can open one to a guest.
- On a `routed` network the host forwards between the guests and the outside
  in both directions and changes no address. The outside needs a route to
  the subnet by way of the host, or a guest's packets leave and nothing
  comes back. Guests are still held to their own addresses, as below, and
  nothing of spawnah's stands between the outside and them: what may reach
  the guests is the host's own firewall's to say.
- On an `isolated` network guests reach each other and get addresses, and
  nothing else: not the outside, and not the host. The host can still open
  connections to them, so SSH from the host works.
- Guests on one network can reach each other, unless `isolate_guests` is
  set (below), and each is held to its own addresses. At a VM's port these are dropped: a frame from another MAC than
  its unit gave it; an IPv4 or ARP packet from an address the network has
  not leased or reserved for it; a frame with a VLAN tag; what a DHCP server
  sends; and a DHCP request made in another VM's name. So a guest cannot
  take another's address, answer for it, give up its lease or hand it a
  router of its own.
- That protection has limits. IPv6 between guests is not looked at. A VM on
  a bridge of the host's is not held to anything. A VM whose unit was
  written in the last second is not yet held. And if the kernel cannot take
  the rules, the network runs without them and says so in its journal.
- With `isolate_guests = true` the VMs on a network do not reach each other
  at all, in IPv4 or IPv6: not directly, and not by way of the host. It is
  for VMs that share a network only because they share a way out. On a
  `nat` or `routed` network each still reaches the host and the outside. On an
  `isolated` one, which already keeps guests from the host, what is left is
  VMs that only the host can open connections to. A network that cannot
  install these rules does not start. Only VMs' own taps are kept apart:
  an interface someone attaches to the bridge by hand is not.
- A VM's `ip` reaches it by DHCP, so the guest must ask for an address in
  the usual way. Giving a running VM an `ip` restarts it.
- Choose an `ip` nothing is using. A VM that already leased it from the pool
  keeps using it until it next renews, up to half an hour, unless restarted.
- A subnet must not overlap any other network the host is on, another
  project's included.

A VM can join a network the host already has instead, by naming its bridge:

```toml
[vm.agent]
image  = "quay.io/fedora/fedora-bootc:45"
bridge = "br0"
```

- The bridge can be one another tool made and serves, such as a libvirt
  network's: the VM then gets its address from that tool, by the MAC the
  spec gives it or spawnah derives for it.
- spawnah attaches the VM to the bridge and does nothing else to it: no
  addresses, no firewall rules, and it never removes it. Whatever serves that
  network gives the VM its address.
- The bridge must exist when `up` runs. When the VM starts, at boot for
  instance, it waits 30 seconds for the bridge and is then tried again a few
  times before it is left stopped; with `restart = "never"`, not at all.
- A bridge that is removed and made again while the VM runs, as restarting
  its connection in NetworkManager does, leaves the VM cut off until it is
  restarted.
- The VM's MAC address is the same on every start, so an address can be
  reserved for it where that network's addresses come from. `status` shows
  it, and `mac` sets it. Left to spawnah it differs from host to host.

### Several network cards

A VM has a network card on each network in `networks`, in the order given,
and one more on `bridge` if it names one:

```toml
[vm.db]
image    = "quay.io/fedora/fedora-bootc:45"
networks = ["lan", "storage"]
bridge   = "br0"
ip       = "10.50.0.20"   # on lan, the first
```

- `mac` and `ip` are the first card's. Each other card has a MAC address
  derived from the names, the same on every start, and takes an address
  from its network's pool. `status` shows the first card's address.
- The guest names its cards by where they sit on its bus, not by the order
  above: tell them apart by MAC address.
- Each network with a way out gives the guest a default route, so a VM on
  two `nat` networks has two. Make the second network `isolated` when it is
  only for reaching other VMs.
- Adding or taking away a card restarts the VM. The first card is made by
  `systemd-vmspawn` and the others are asked of QEMU directly, which is why
  the first is the only one whose address can be set.

## Images

`up` runs the image's own `bootc` as root on the host, with full privileges,
to install it to a disk. Use only images you would run as root, and name them
by digest (`image@sha256:...`) if the tag is not yours to control.

An image the registry could not be asked about when the plan was made is
fetched as `podman pull --policy=newer` fetches it: what the registry has is
pulled when it differs from the copy on the host, and the copy on the host is
used when the pull fails, whatever the reason. So an image built on the host
and never pushed works, as does `up` with the network down; and a login that
has stopped working, or a name that is wrong but present on the host, passes
for as long as the host has a copy. An image the registry did answer for is
pulled from it, and `up` stops if that fails.

The keys under `[vm.NAME.install]` are passed to `bootc install`, which is the
image's own: an image whose bootc is older, or that lacks what an option
needs, fails to build and says why with `-v`. Each is part of what the disk
is, so changing one rebuilds the disk.

To build one VM's disk again when nothing about it has changed, name it:
`spawnah up --replace web`. The VM is planned as a replace, which `up` asks
about as for any other, and `plan --replace web` shows the plan without
doing it. The VM's data disk is kept. The flag may be given more than once.

`plan` and `up` ask the registry what each image's name stands for now, and a
VM whose disk was built from something else is planned as a replace:

```
 -/+ vm.web  replace: image (quay.io/example/os:1 has moved) (disk rebuilt, DATA ON IT IS LOST)
```

- So a tag that is rebuilt upstream rebuilds the VM at the next `up`, which
  asks first, as for any replace; `up -y` does not ask. A name with a digest
  in it never moves and is the way to hold a VM still.
- An image that cannot be looked up gets a `note:` line and is planned as if
  it had not moved: with no network, or a name that gives no registry. A
  plan with nothing else in it then says that it could not check, and does
  not say the host matches the spec.
- A name under `localhost/`, where podman keeps images built on the host, is
  asked of root's podman, not a registry: building it again moves it as a
  new push moves a tag. See templates, below. Only root's podman has these,
  so a `plan` without sudo says it could not check them.
- A VM is only checked once its disk has been built while the image could be
  looked up. One made before that is not checked until its disk is next
  rebuilt, and `plan` and `up` say so in a note whenever the registry
  answers. An ephemeral VM is not left so: it is refreshed, since a new disk
  costs it nothing.
- Only a registry reached over HTTPS with a certificate the host trusts is
  asked, with the login `auth_file` holds for it as a user and password.
  podman's own registry settings, mirrors and credential helpers included,
  are not read.

### Templates: images of your own

A bootc image is a container image, so a VM template is a `Containerfile`
on top of one: what every VM of a kind should have, built once on the host
and named under `localhost/`.

```dockerfile
# Containerfile
FROM quay.io/fedora/fedora-bootc:45
RUN dnf -y install tmux htop && dnf clean all
COPY motd /etc/motd
```

```sh
sudo podman build -t lab-base:1 .
```

```toml
[vm.web]
image = "localhost/lab-base:1"
```

- Build it with `sudo`: spawnah runs as root and uses root's podman, which
  keeps images apart from your own.
- Building it again under the same name is a new image: `plan` shows each
  VM on it to be replaced, with its disk, and an ephemeral VM gets it at
  its next start after `refresh`. A container on it is restarted onto it.
- Templates can build on each other, `FROM localhost/lab-base:1`, so a
  change to the base is one build, then one for each on it.
- A new tag, `lab-base:2`, leaves the VMs on `:1` as they are until their
  spec names it.
- Building it again with nothing changed, every step from podman's cache,
  gives the same image and moves nothing; a step that runs again, or
  `--no-cache`, gives a new one even if what it makes is the same.
- A VM or container made from a `localhost/` image before spawnah checked
  them is matched with what it was made from by the cache's note of it, so
  nothing is replaced or restarted for that alone.

The disk built from an image is kept, so the next VM from the same image,
size and install options is a copy and not a build. `destroy` leaves these
disks where they are. `sudo spawnah images` lists them with what each was
built from and the VMs, of any project, that were copied from it:

```
DISK                              IMAGE                           SIZE  ON DISK  BUILT             VMS
db5a09b7846dfcbdef38edcb1a6cd0ad  quay.io/fedora/fedora-bootc:45  10G   2.0G     2026-12-05 10:35  lab/web
```

Images unpacked for containers are listed after the disks, with the
containers that run from each:

```
UNPACKED                          IMAGE                                    ON DISK  UNPACKED AT       CONTAINERS
5f1d0c2e4b8a9d7c6e3f2a1b0c9d8e7f  docker.io/library/caddy:2 @f8b7d1a2c3e4  48M      2026-12-06 20:10  lab/caddy
```

`sudo spawnah images prune` removes the disks no VM on the host was copied
from, the unpacked images no container runs from, and what builds and
unpacks that were killed left behind. A VM is never affected:
its disk is its own copy. Removing a disk only costs a build the next time
something needs it.

- A VM made before spawnah recorded where a VM's disk came from is named in
  the output, and the disk it was copied from counts as unused. Replacing
  such a VM puts it on record.
- Neither `prune` nor `rm` runs while an `up` is running, and each says so.
- Only the disks spawnah built are listed or removed. Anything else in the
  directory is left alone.

`sudo spawnah images rm DISK...` removes the disks or unpacked images named,
by the name the listing gives or the start of it. It refuses a disk some VM
is on record as copied from and an image a container runs from, and removes
nothing if any of the names is wrong.

podman's names work too: `spawnah image ls`, `spawnah image rm` and `spawnah
rmi`, and `spawnah image prune -a`. Without `-a`, podman's prune removes far
less, so spawnah's refuses and says what it would do. `rm` and `rmi` refuse
podman's `-f`: spawnah never removes a disk or image in use.

A private image needs a login for its registry. Root does not see a login made
by your own `podman login`, so write one to a file that stays and name it in
the spec:

```sh
sudo podman login --authfile /etc/spawnah/auth.json registry.example
```

```toml
auth_file = "/etc/spawnah/auth.json"
```

A relative path is taken from the spec's directory. spawnah passes the path to
podman when it pulls and never reads the file. Changing `auth_file` changes no
VM. The guest gets no login from it: an image that updates itself from a
private registry needs its own.

## Credentials

```toml
[vm.runner.inject.credentials]
"runner.token" = "/etc/spawnah/runner-token"
```

Each entry names a [systemd credential](https://systemd.io/CREDENTIALS/) and
the file on the host that holds its value. A relative path is taken from the
spec's directory, and `~` is the home of whoever runs spawnah, through `sudo`
included. The guest finds the value in `/run/credentials/@system/`, and
a service there takes it with `ImportCredential=` or `LoadCredential=`.

- The file is read every time the VM starts, so the guest gets a new value at
  its next start. `plan` sees a changed name or path and never the content: it
  shows no change when only the file's content differs.
- spawnah does not read or copy the file. The value is in no unit, no plan and
  no command line (checked with systemd 262).
- The path is one of the VM's settings: moving the file, or the spec beside
  it, restarts the VM at the next `up`.
- The file must exist when the VM starts, or the VM does not start. `up` checks
  that it does.
- The names spawnah and systemd-vmspawn set themselves, such as
  `system.hostname`, are refused here.

A credential can also come from a command, for a value that must be new at
every start, such as a token that works once:

```toml
[vm.runner.inject.credential_commands]
"runner.token" = ["/usr/local/bin/mint-runner-token", "--repo", "example/app"]
```

- The command is a list of words, the first the program's full path. The
  program, and every directory above it, must be root's own and writable by
  nobody else, as written and where any link in the path leads: `up` refuses
  one that another user could change, since it is run as root. It runs on the
  host as root, with no shell, before every start of the VM: at `up`, at boot,
  and whenever systemd starts the VM again: an ephemeral VM's, or one with
  `restart = "always"`, after its guest powers off.
- What it prints is the value, less one newline at the end. It has 30 seconds.
  If it fails, prints nothing or runs out of time, the VM does not start and
  is tried again, unless it has `restart = "never"`: that one stays down until
  `spawnah up` or `systemctl start`.
- A VM in trouble is tried again more slowly the longer the trouble lasts:
  every few seconds for the first minute, then every 20 seconds or so, then
  once a minute, and after half an hour once every five minutes. Trouble is
  a command that fails, or a VM that stops within ten seconds of starting,
  as when `systemd-vmspawn` cannot run it: without this a new value, which
  may be a token that works once, would be made every few seconds for ever.
  It is over when the VM has stayed up for ten seconds.
- Nothing gives up, so the VM comes up by itself when what was wrong is put
  right. `spawnah up` tries at once, whatever went before.
- A VM with such a command waits 5 seconds before any restart, an ephemeral
  VM's included.
- A reboot inside the guest is not a start: the guest keeps the value it has.
- The command runs with systemd's bare environment: no `HOME`, and a short
  `PATH`. A tool that reads its login from your home needs telling where,
  which `[vm.NAME.inject.credential_env]` is for: a table of variables given
  to every credential command of the VM, and to nothing else.

  ```toml
  [vm.runner.inject.credential_env]
  HOME          = "/var/lib/mint"
  GH_CONFIG_DIR = "/etc/gh"
  ```

  A value is taken as written: `~` and `$PATH` in it stay as they are, and a
  `PATH` set here replaces the command's. Do not put a token or a password
  here. The values are in the VM's unit, which anyone on the host can read.
- It also runs with a `/var/tmp` of its own: empty, in memory, a tenth of the
  host's RAM at most, and gone when the command ends. A command that pulls a
  container image, or keeps a cache there, wants another place for it.
- The value is held in memory on the host, readable by root only, for as long
  as the VM runs. The command's words are in the VM's unit, and what it prints
  as errors is in the journal, which others on the host can read: keep secrets
  out of both.

## Files

```toml
[vm.web.inject.files]
"/etc/motd" = "motd"
"/etc/app/app.conf" = "~/lab/app.conf"
```

Each host file is written to its path in the guest at every boot, over what
is there, a link included, with the host file's mode, owned by root;
directories on the way are made. It is for a few small files a template
should not hold, such as a VM's own configuration. They go to the guest as
the `tmpfiles.extra` credential, which its `systemd-tmpfiles` reads at
boot, so the image needs nothing of spawnah's.

- They are as `inject.credentials` are: read as root every time the VM
  starts, so a restart is enough for the guest to have what a file holds
  now. `plan` sees a changed path and never the content. `up` checks that
  each is there; one that is not there when the VM starts keeps it from
  starting, and says why in its unit's journal.
- What they hold is in no unit, plan or command line: only root can read it
  on the host, and only root in the guest, in `/run/credentials/@system/`.
- They may be about 26 KiB in all: `up` refuses more. A VM's credentials
  go to it in its firmware's tables, in base64, which have room for about
  40 KiB of them; past that the guest is given none of them, its SSH keys
  and hostname included. Put what is larger in the image.
- A path under `/usr` is read-only in a bootc guest and is not written.
- `inject.credentials` cannot have a `tmpfiles.extra` of its own as well:
  put those lines in a file here, or the files in those lines.

## Secrets

A secret that sits on the host as a plain file is in every backup and disk
image of the host. spawnah takes files encrypted with
[`systemd-creds`](https://www.freedesktop.org/software/systemd/man/latest/systemd-creds.html)
wherever it takes a secret, and has systemd decrypt them in memory when they
are used. Such a file is named `*.cred`, and for a guest's credential and for
`auth_file` the name is what says so: a plain file named `x.cred` stops the
VM starting, and an encrypted one named otherwise is passed on as it is,
encrypted.

```sh
(umask 077; systemd-creds encrypt --name=gh.pat --tpm2-pcrs= - /etc/spawnah/gh-pat.cred)   # the secret on standard input
```

`--name` has to be the name the file is used under in the spec: systemd
refuses a file encrypted for another name. With `--tpm2-pcrs=` the file is
bound to the host's TPM and to nothing about what the host has booted, so an
update of the host does not make it unreadable; left out, it is bound to
Secure Boot's state as well. The file also needs the host's own key,
`/var/lib/systemd/credential.secret`, to be read. `systemd-creds` writes
the file for anyone to read, which matters on a host with no TPM, where that
key is all that protects it: hence the `umask`.

- **For a credential command**: `[vm.NAME.inject.secrets]` maps names to
  encrypted files. The command finds each as a file,
  `$CREDENTIALS_DIRECTORY/NAME`. They are not passed to the guest. Several
  VMs can name the same file, under the one name it was encrypted for.

  ```toml
  [vm.runner1.inject.secrets]
  "gh.pat" = "/etc/spawnah/gh-pat.cred"
  [vm.runner1.inject.credential_commands]
  "runner.token" = ["/usr/local/bin/mint-runner-token", "runner1"]
  ```

- **For the guest**: a file under `inject.credentials` whose name ends
  `.cred` is decrypted and passed to the guest as that credential.
- **For pulling images**: an `auth_file` whose name ends `.cred` is decrypted
  into a file in memory for the length of the command, for root only, and
  removed when the command ends. `--name` does not matter for it. `plan` as
  an ordinary user cannot decrypt it and says that it could not check the
  images; `up` and `refresh` stop if they cannot.

What this protects and what it does not:

- The plain text is never in a file on disk, a unit, a command line or an
  environment variable. It is in memory, in files only root can read: a
  VM's while the VM runs, the login for pulling while a command runs.
- `up` tries each encrypted file before it stops anything, so a file that
  will not decrypt, or was encrypted under another name, is said then and
  not found at the VM's next start. One that stops decrypting later, after a
  TPM reset for instance, keeps the VM from starting, and `status` says so.
- Root on the host can decrypt everything: this keeps secrets out of
  backups, images and stray reads, not from the host's administrator.
- On a host with no TPM, `systemd-creds` uses a key kept on the host's disk
  instead, and the file is then only as safe as that disk.
- A host that is rebuilt, or whose TPM is reset, cannot read the files:
  encrypt them again.

## Secure Boot

`secure_boot = true` boots the VM with Secure Boot enforced by the keys the
host's firmware ships with: Microsoft's and the distribution's, which is what
a stock image is signed for.

For an image signed with your own keys, give the VM a file of firmware
variables that has those keys enrolled:

```toml
[vm.web]
secure_boot = true
secure_boot_vars = "/etc/spawnah/my-keys.qcow2"
```

- The VM's variables start as a copy of the file, on firmware that has no
  keys of its own. The firmware itself stays the host's.
- The file must be in the format of that firmware's variables.
  `systemd-vmspawn --secure-boot=yes --firmware=describe` names the firmware,
  and its `nvram-template` is an empty file of the right format to enrol
  keys into.
- spawnah does not look inside the file. One with no keys in it boots the
  guest in setup mode, which enforces nothing: check with `bootctl status`
  or `mokutil --sb-state` in the guest.
- The file has to stay where the spec says it is: every command reads the
  spec's files, `down` and `destroy` included.
- A file with other content is a change to the VM: `up` restarts it with
  new variables made from the file and removes the old ones, so that keys
  taken out of the file are not left in force. The disk is kept.

## Ephemeral VMs

`ephemeral = true` gives a VM a root that is new at every start, for jobs that
must not see what the last one left: a CI runner, for instance.

- What the guest writes goes to a throwaway layer beside the VM's disk, not to
  the disk, and is deleted when the VM stops. The disk is as the image built
  it for a VM that was ephemeral from the start; turned on later, it is as the
  VM last left it.
- Project and VM name together may be 32 characters at most. It takes disk space while the VM
  runs, as much as the guest has written.
- A guest that powers itself off is started again, with a new root.
  `spawnah down` and `systemctl stop` stop it and it stays stopped.
- A reboot inside the guest keeps what was written: only a power-off, or a
  stop from the host, gives a new root. A reset by the guest's watchdog is
  such a reboot: the guest comes back with the root, and the credentials, it
  had.
- `max_uptime = "7h"` has the host stop a VM that has run that long from one
  start, as `systemctl stop` would, and start it again with a new root. A data
  disk is kept, as at any stop. It is for a guest that is stuck where nothing
  inside it can tell: one that never finished booting, or hangs outside its
  kernel. Set it longer than the longest job. The journal says "Service
  reached runtime time limit" under the VM's unit, and `status` counts the
  restart.
- `healthy_status = "runner registered"` holds the guest to saying when it is
  in working order. A start that ends without the guest having reported that
  status, other than by a stop from the host, counts as trouble, however long
  it ran: the next starts wait, 15 seconds after a minute of it, a minute
  after five and five minutes after half an hour, and `status` says since
  when and why. A start whose guest does report it ends the trouble at once.
  It is for a guest that boots, fails at what it is for and powers off, over
  and over: a runner that cannot register, say, which would otherwise be
  given a new token every half minute. A guest that works is never slowed,
  however short its jobs.

  The guest reports it by writing the line `STATUS=runner registered` to the
  socket systemd names in the credential `vmm.notify_socket`
  (`vsock-stream:2:PORT`: connect to CID 2 at that port). The text has to
  be one that only the guest's own work sends, and is matched whole: the
  guest's systemd reports statuses of its own the same way, `Ready.` among
  them. From a root shell, `NOTIFY_SOCKET=$(cat
  /run/credentials/@system/vmm.notify_socket) systemd-notify --status="runner
  registered"` sends it. From a service on Fedora, SELinux stops
  `systemd-notify` opening the socket, and a few lines of Python or anything
  else that connects and writes the line do instead:

  ```python
  import socket
  _, cid, port = open("/run/credentials/@system/vmm.notify_socket").read().strip().split(":")
  s = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
  s.connect((int(cid), int(port)))
  s.send(b"STATUS=runner registered\n")
  ```
- The TPM's state and the firmware's variables are kept across starts, until
  the VM moves to a new image (below). Credentials are passed in again at
  each start.

### Moving to a new image

An ephemeral VM whose image's tag has moved is not replaced on the spot. The
plan shows a refresh:

```
   ^ vm.run1  refresh: image (ghcr.io/example/runner:main has moved) (a new disk from its next start; nothing is stopped)
```

`up` puts a disk built from the new image beside the VM's own, and the VM
changes over to it at its next start: when its guest next powers off, for a
VM that takes one job at a time. Nothing is stopped and nothing is asked,
since such a VM keeps nothing on its disk. The TPM's state and the firmware's
variables start afresh with the new disk.

`spawnah refresh` does only that part of a plan and leaves the rest to `up`,
so it is safe to run unattended. A timer keeps the VMs on the current image:

```ini
# /etc/systemd/system/spawnah-refresh.service
[Service]
Type=oneshot
ExecStart=/usr/local/bin/spawnah refresh -f /etc/spawnah/lab.toml

# /etc/systemd/system/spawnah-refresh.timer
[Timer]
OnCalendar=*:0/15
[Install]
WantedBy=timers.target
```

A VM that keeps its disk is never touched by `refresh`: a moved image is a
replace for it, which loses the disk and is `up`'s to do, with its question.

- The cached disk of the old image is removed once no VM on the host is
  copied from it, so a tag that moves often does not fill the disk.
- A VM changes over when it next starts, so one that never stops never does.
  A VM that is not running when the disk is put by is started on it,
  unless `down` or `stop` stopped it: `refresh` leaves that one stopped,
  and `up` starts it.
- `refresh` exits 1 if it could not look an image up, having done what it
  could: a registry it cannot reach, or a login that has stopped working, is
  then a failed timer and not a silent one.
- Only one of `up`, `refresh`, `down`, `destroy`, `start`, `stop` and
  `restart` changes a project at a time. `refresh` stands aside for another
  that is running; the others say so and stop: a `stop` while an `up` or
  `refresh` is building a disk is refused, to be run again once it is done.
- After a new version of spawnah has changed how ephemeral VMs are run, the
  plan shows them as updates, and `refresh` leaves them alone until one `up`
  has been run.

## Data disks

`data = "20G"` gives a VM a second disk that outlives the first. It is kept
when the VM's disk is rebuilt for a new image, size or install option, and it is not thrown
away with an ephemeral VM's root.

- The guest sees an empty second virtio disk from early boot, `/dev/vdb` on the
  images tested, with no serial number. Formatting and mounting it is the
  image's job. A line in `/etc/fstab` that names the device and has
  `x-systemd.makefs` does both:

  ```
  /dev/vdb  /var/lib/data  ext4  x-systemd.makefs  0 0
  ```

  A filesystem label only exists once the disk has a filesystem, so it is
  something to mount by afterwards, not what a first boot can find the disk
  with.
- A larger `data` grows the disk at the next `up`, which restarts the VM;
  growing the filesystem is the guest's job. A smaller one is refused.
- A disk left behind under the VM's name, by a unit file that was lost for
  instance, is attached again and not replaced.
- Taking `data` out of the spec detaches the disk and keeps it. Putting it back
  attaches the same disk.
- Deleting the VM, or `destroy`, deletes the disk.
- A VM that had a data disk and is found without one is not given a new one:
  `up` stops and says so. The usual cause is that what holds
  `/var/lib/storage` is not mounted, and an empty disk made in its place
  would be formatted and used by the guest.
- The disk is the file `/var/lib/storage/spawnah-PROJECT-NAME.volume`.

## Containers

A container runs an OCI image under `systemd-nspawn`, as podman would: the
image's own program, environment and working directory, unless the spec
says otherwise. Everything it writes goes when it stops, except what is in a
bind.

```toml
[container.caddy]
image    = "docker.io/library/caddy:2"
binds    = ["Caddyfile:/etc/caddy/Caddyfile:ro",
            "site:/srv:ro",
            "/var/lib/caddy:/data"]
networks = ["lan"]
ip       = "10.50.0.30"
memory   = "256M"
```

| Key | Default | |
|---|---|---|
| `container.NAME.image` | required | The image it runs, such as `docker.io/library/caddy:2`. `up` pulls it with podman and unpacks it |
| `container.NAME.entrypoint` | the image's | Replaces the image's entrypoint, and drops the image's command too, as `podman run --entrypoint` does |
| `container.NAME.command` | the image's | Replaces the image's command: the arguments after the entrypoint, or with none the program and its arguments. The program is looked for in `PATH` |
| `container.NAME.env` | the image's | Added to the image's environment, over a name it has too |
| `container.NAME.workdir` | the image's, or `/` | Where it starts, inside the container |
| `container.NAME.user` | the image's, or root | Who it runs as, inside the container. nspawn looks any user but root up with the image's own `getent`, which many small images lack: `up` refuses one with none, and `user = "root"` overrides an image's user |
| `container.NAME.binds` | none | Any number of `HOST:CONTAINER` or `HOST:CONTAINER:ro`, each a file or a directory. A relative `HOST` is from the spec's directory. `CONTAINER` need not be in the image |
| `container.NAME.credentials` | none | Credential name to host file, read at each start, for the program to read from `$CREDENTIALS_DIRECTORY`. A file ending in `.cred` is decrypted with `systemd-creds` first |
| `container.NAME.capabilities` | none | Added to nspawn's own set, such as `CAP_NET_RAW` |
| `container.NAME.memory` | no limit | At least 16M |
| `container.NAME.cpus` | no limit | CPU time, such as `0.5` |
| `container.NAME.restart` | `always` | `always`, `on-failure` or `never`. Restarts come after 1 second at first and slow down to one every 5 minutes for as long as it keeps stopping |
| `container.NAME.autostart`, `depends_on`, `labels` | | As for a VM. `depends_on` may name VMs and containers, and they theirs |
| `container.NAME.networks` | none | Up to 16 of the spec's networks, an interface on each. See networks, below |
| `container.NAME.ip`, `mac` | none, derived | As for a VM: the first interface's |
| `container.NAME.bridge`, `macvlan`, `ipvlan`, `interface` | none | At most one: an interface on a network of the host's. See the host's networks, below |
| `container.NAME.address`, `gateway` | | That interface's address, such as `192.168.1.50/24`, required, and its default route |

- The image is pulled and unpacked once per digest, under
  `/var/lib/spawnah/images/trees`, and containers of the same image share
  it. It is never written: each container has a layer over it, in memory,
  that goes when it stops or restarts. Write what must last, and anything
  large, to a bind.
- What the image declares beyond its program, environment, working directory
  and user is not used: its `VOLUME`s are not made, so give each a bind, and
  its `EXPOSE`d ports are not published. A container is reached at its own
  address on a network, below, or shares the host's.
- A tag is looked up at each `plan` and `up`, as for a VM. One that has moved
  restarts the container on the image as it now is: an update, not a
  replace, since the container keeps nothing. A name with a digest in it
  never moves, and a `localhost/` one is not looked up.
- With no `networks` it shares the host's network: what it listens on, the
  host listens on. It cannot listen on a port below 1024 there, 80 and 443
  included: root in the container is not root on the host, and the host's
  network is not the container's to open. Give it a network for those.
- Its users are its own, mapped onto an unprivileged range of the host's,
  root included, without a file of the image being changed.
- A writable bind is mapped the same way, so a host file of user N is user
  N's inside. Give the host's side to the user the program runs as in the
  container, with tmpfiles.d for instance: spawnah chowns nothing.
- nspawn's small init is PID 1 and the program PID 2, so that stopping the
  unit stops the program with SIGTERM, as for any service, and waits for it.
- `sudo spawnah exec NAME` runs a shell in the running container, and
  `sudo spawnah exec NAME COMMAND ARG...` a command, as `podman exec` does:
  in its namespaces and its cgroup, so its memory limit holds and a stop
  ends it, as the user its program runs as, in the program's directory and
  with its environment. `-u root`, or `-u 1000` or `-u 1000:1000`, runs it as
  another user. It ends with the command's exit status. A shell needs the
  image to have `/bin/sh`; a distroless one has none, but any program it has
  runs. The command never gets your terminal: on one it gets a terminal of
  its own whose bytes spawnah copies, so nothing left running in the
  container can read what you type after it ends. It is not confined as the
  program is: nspawn's limits on capabilities and system calls are not
  applied to it, only the container's namespaces and its user mapping, so
  root in the container is still not root on the host. As with podman,
  `-t` gives it a terminal even when spawnah is not on one, and `-i` pipes
  even when it is; `-it` is the same as neither, on a terminal.
- `spawnah logs NAME` prints what the container's program has printed, from
  the journal, as `podman logs` does: `--follow` (or `-F`; `-f` is the spec
  file's) goes on, `-n 50` gives the last 50 lines, `--since -1h` or
  `--since today` only what came since, and `-t` when each line came. It is
  the journal's to allow: root, or a member of `systemd-journal` or `wheel`.
  For a VM it is `systemd-vmspawn`'s, and its console's with
  `log_console = true`.
- `spawnah ps` lists the VMs and containers that are up. `sudo spawnah ps
  NAME`, or `sudo spawnah top NAME`, lists the processes in a container,
  as `podman top` does: their PID and user as the container numbers them,
  processor time, memory and command line, read from the host's `/proc`,
  so an image needs no `ps` of its own. `--json` prints them for a program.
- `sudo spawnah cp SRC DEST` copies a file or a directory between the host
  and a running container, one side written `NAME:PATH`, as `podman cp`
  does: `spawnah cp Caddyfile web:/etc/caddy/`, `spawnah cp web:/var/log
  ./logs`. Into a directory that is there it copies into it, otherwise as
  that name; `SRC/.` copies what a directory holds. A host path that starts
  with the name of a container is written `./web:x`.
  - `PATH` is followed as the container follows it, links and all, so it
    leads nowhere outside the container. Below it nothing is followed: a
    link is copied as a link, and one where a copy goes is replaced, not
    written through.
  - On the container's side it acts as the container's root, without root's
    rights over files: what it copies in belongs to that root, and what that
    root could not read, such as a file of mode 000, is left out and named
    at the end, with exit status 1. Devices, pipes and sockets are left out
    too, and so is what changed in the container while it was copied. A
    container whose init is not in the user namespace nspawn gave it is
    refused.
  - Modes are kept, but what it makes on the host is made by root and is
    writable by no one else; a directory that is there keeps its own mode.
    A file that is there is replaced, not written into, so it is root's
    after, with the mode it was copied with.
  - A file is copied as large as it was when it was looked at, holes kept:
    one the container goes on writing to is not followed. Ctrl-C ends a
    copy where it is, and leaves what was copied so far; a second ends
    spawnah at once.
  - The host's side is followed as root follows it: name a host path that
    the container cannot change, not one in a bind it writes to.
  - What is copied in is in the container's layer in memory, and goes when
    it stops: copy into a bind what must last. A VM's files are not reached
    yet.
- `destroy` leaves its binds as they are, and removes the unpacked image
  once no container runs from it. Changing a setting restarts it.
- A new version of spawnah that runs containers differently shows each in
  the plan as an update, "rendered differently by this version of spawnah",
  and `up` restarts it once. This version does: a container stopped just
  after it started used to take a minute to stop and fail its next start.
- A VM and a container may not have the same name: both are machines.
- Not yet: devices such as GPUs, seccomp changes.

### Containers on networks

```toml
[container.web]
image    = "docker.io/library/busybox:1"
command  = ["httpd", "-f", "-p", "80", "-h", "/srv/www"]
networks = ["lan"]
ip       = "10.50.0.30"
```

A container with `networks` runs in a network namespace of its own, made
before it starts and taken away when it stops, and is on those networks the
way a VM is:

- It has an interface on each, `eth0` on the first and so on, which is a
  port of the network's bridge. The network's firewall and
  `isolate_guests` hold it as they hold a VM's card.
- spawnah asks the network's DHCP server for each interface's address
  before the program starts, as the program has nothing in it to ask, and
  asks again at each start. Nothing renews it while it runs: after the
  lease's hour the address stays the container's only for as long as the
  network has others to give out. Give the container `ip` to keep its
  first address whatever the network's pool does; with it, a start waits
  for that address.
- Each network with a way out gives it a default route; the first one's is
  preferred.
- It has no address of the host's: it is reached at its own, as a VM is,
  from the host, from VMs and containers on the same network, and from
  outside as the network's mode allows.
- Its DNS servers are the ones the host's `systemd-resolved` uses, from
  `/run/systemd/resolve/resolv.conf`; `up` refuses one on networks without
  that file. One on `isolated` networks only, which could reach no server,
  is given none.
- The first container on a network restarts the network, and the VMs on
  it, once: a network that was started by an older spawnah would not hold
  the container's port to its addresses.
- The namespace lets an unprivileged program listen on ports below 1024 and
  ping. Root in the container is an unprivileged user on the host and has
  no say over the namespace otherwise: it cannot change its addresses or
  routes, and `CAP_NET_ADMIN` or `CAP_NET_RAW` in `capabilities` do not
  apply to it.

### Containers on the host's networks

```toml
[container.web]
root    = "/usr/share/homelab/oci/web"
command = ["/bin/httpd", "-f", "-p", "80", "-h", "/srv/www"]
macvlan = "enp1s0"
address = "192.168.1.50/24"
gateway = "192.168.1.1"
```

One of these puts the container on a network the host is on, beside any
`networks` of the spec's:

| Key | The container's interface |
|---|---|
| `bridge = "br0"` | A veth whose host end is a port of the host's bridge `br0` |
| `macvlan = "enp1s0"` | A macvlan on the host's NIC: on that NIC's network with a MAC of its own, derived from the names and the host |
| `ipvlan = "enp1s0"` | An ipvlan on the host's NIC: on that network under the NIC's MAC, for a network that allows one MAC per port |
| `interface = "enp5s0"` | The host's NIC itself, taken from the host while the container runs and given back, down, when it stops |

- It has the fixed `address` and, with `gateway`, a default route through
  it, which is preferred to the spec's networks'. Nothing gives it an
  address there: a lease from that network's DHCP server would have to be
  renewed, and nothing in a container that runs one program does that.
  Choose an address that network's DHCP server does not give out.
- Its interface is `eth0` after the spec's networks, `eth1` after one, and
  so on; a NIC moved in keeps its name, which must not be one of those.
- `up` refuses to take a NIC the host's default route goes through, or one
  that is a port of a bridge or a bond. A NIC one container takes may not
  be used by anything else in the spec, and no NIC may carry both a
  macvlan and an ipvlan. The address must not be in one of the spec's
  networks, nor another container's.
- One with neither `gateway` nor a spec's network with a way out is given
  no DNS servers, as one on `isolated` networks is.
- A macvlan cannot reach the host on the same NIC, nor the host it: the
  kernel passes nothing between them. Use `bridge` for a container the host
  must reach, or give the host a macvlan of its own on the NIC.
- spawnah's firewall is not on these networks: the container is reached
  there as the network allows.

## Disks from elsewhere

A VM can start from a disk that was not built from an image, such as one a
libvirt VM ran on, by naming the file in place of `image`:

```toml
[vm.legacy]
disk_from = "/var/lib/libvirt/images/legacy.qcow2"
disk      = "40G"
```

- `up` copies the file, as raw, to be the VM's own disk, and grows the copy
  to `disk` if it is smaller. The file itself is never written, and nothing
  of it is shared with the VM.
- Once made, the VM's disk is its own. Changing the file changes nothing;
  `up --replace NAME` makes a new copy, losing what is on the VM's disk.
  Naming another file is a replace too.
- The guest has to boot as `systemd-vmspawn` runs it: with UEFI unless
  `firmware = "bios"`, from a virtio disk, with a virtio network card.
  Credentials only take effect in a guest with systemd that reads them.
- `install` keys are refused: there is no image to install. There is no
  image to look up either, so `refresh` has nothing to do for the VM.
- A qcow2 file that reads another file, a backing file or an external data
  file, is refused: `up` runs as root, and would copy whatever that other
  file is into the VM, and a guest can write such a header into a raw disk
  of its own. Flatten such a file first, knowing what it reads:
  `qemu-img convert -O qcow2 IN.qcow2 FLAT.qcow2`. Other formats are refused.
- The copy needs room for the whole disk, holes kept as holes, and
  `qemu-img`, which comes with QEMU.

## Guest images

- Match the guest's network card by MAC address or type, not by name. The name
  a card gets depends on how the VM is built, and an image that waits for one
  particular name gets no address.
- What `inject` passes in reaches the guest as systemd credentials, which
  anything running as root in the guest can read.
- `systemd-vmspawn` gives every guest a key of its own for SSH over the
  VM's vsock, so root on the host can log in to any guest whose image
  listens there, whatever keys the spec injects. `spawnah exec` uses it.
- `inject.hostname` only applies to an image with no hostname of its own: a
  static `/etc/hostname` in the image wins.
- A `nat` or `routed` network's traffic is forwarded by the host, so the host's firewall must
  allow forwarding from the network's bridge to the uplink, and for a
  `routed` one from the uplink to the bridge as well. With firewalld a
  bridge in no zone is treated as the default zone, which works when the
  uplink is in that zone and the zone forwards within itself (the default).
  Between two bridges that are in no zone it did not on the host this was
  tried on (Fedora 45): firewalld rejected what one spawnah network sent to
  another, whatever their modes. Put the bridges in a zone that allows it.

## Requirements

spawnah runs as root only. It installs system units, builds disks, and makes
bridges, firewall rules and taps, and a VM runs as a system service. There is
no rootless mode.

- systemd with `systemd-vmspawn`, and the QEMU, UEFI firmware and `swtpm` it runs
- KVM
- podman, to pull images and run `bootc install`; its `pull` must have `--policy` (6.1 is what is tested)

`spawnah check` reports each of these as ok or failed, and the two that only
some VMs need (Secure Boot firmware and `swtpm`) as ok or missing.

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
