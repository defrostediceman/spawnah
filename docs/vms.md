# VMs

A VM's disk is built from a bootc image with `bootc install to-disk`, once per
image and size, and cloned for each VM. SSH keys and the hostname reach the
guest as systemd credentials at boot, so the disk itself is never edited.

## Console & exec

`spawnah exec --console web` attaches your terminal to the VM's serial
console; `exec` with no command does too, for a guest that does not answer
SSH (see below). It needs no network or SSH in the guest, only a serial
getty, and shows the console's recent output first, boot messages included:
it is how to reach a guest that does not boot as far as SSH. Ctrl-] detaches
and leaves the VM running; `--escape '^A'` makes it another key, for a
terminal that keeps Ctrl-] to itself. Ctrl-] is never sent on to the guest,
whichever key detaches. Only root on the host can reach a VM's console.

The console is a virtio one, `hvc0` in the guest. `console = "serial"`
makes it the guest's first serial port instead (`ttyS0`, or `ttyAMA0` on
aarch64), for a guest that only writes to that, such as a UKI whose command
line says `console=ttyS0`. Everything above works the same on either.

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

## Display

A VM has no screen unless it asks for one. `display = "vnc"` gives it a
graphics card (`virtio-vga`; `virtio-gpu-pci` on aarch64), a virtio keyboard
and tablet, and has QEMU serve the screen as VNC on a unix socket beside its
console:

```
/run/spawnah/<project>-<vm>/vnc
/run/spawnah/<project>-<vm>/console
```

Both are root's, in a directory only root may open, and there while the VM
runs. The VNC socket speaks plain RFB with no password, so it is never on a
network port: whoever can open it has the screen and the keyboard. It is for
a console in a tool that runs as root on the host, such as Cockpit with
cockpit-machined, which looks for these two paths. The serial console and
`spawnah exec --console` are as they were.

## Panics, watchdog & CPU

A guest whose kernel panics normally halts, and the VM then stays running and
unreachable. `reboot_on_panic = true` under `[vm.NAME.inject]` makes the guest
reboot ten seconds after a panic instead.

An ephemeral VM on an x86 host ends when its guest's kernel panics, and is
started again with a new root, whether or not `reboot_on_panic` is set. The
guest reports the panic to a device of QEMU's, `pvpanic`, so one that panics
before it has loaded that device's driver (`pvpanic-mmio`) halts as any other
does. A VM an older spawnah started has the device from its next start.
Nothing in the VM's journal says it was a panic: `log_console = true` keeps
what the kernel printed. Any other VM, and every VM on aarch64, is as above.

A guest has a watchdog, `iTCO_wdt` at `/dev/watchdog0`, which resets the VM
when the guest stops feeding it: twice its timeout later, a minute by
default. Nothing uses it unless the guest does, with `RuntimeWatchdogSec` in
its systemd configuration for instance. A reset is a reboot inside the VM: the
host's unit does not restart.

A guest's CPU is the host's own model, with its virtualisation extensions,
and where the host's KVM allows nesting the guest has `/dev/kvm`: a VM can
run VMs.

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

A VM with `tpm = true` as well has been seen to stall before it boots, on one
host with QEMU 10.2 (Fedora 44's) and a Xeon Gold 5416S (Sapphire Rapids): the
Secure Boot firmware, which runs in SMM, spun a virtual CPU at 100% for one to
several minutes before its first `BdsDxe` line, with either TPM interface, at
every start. Secure Boot or a TPM alone started in about a second there. QEMU
10.2 is the suspect, but not proven to be the cause: a start with QEMU 11.2-rc1
there took 2 seconds, though it differed in other ways too, and a Core 3 N355
host with QEMU 10.2 did not stall. With `log_console = true` the firmware's
`BdsDxe` lines are in the VM's journal, so a VM held there shows none for
minutes after its start.

QEMU 10.2 and later can also hang any guest as it starts, with a CPU at 100%,
where its main loop waits by io_uring. A VM's unit keeps QEMU from io_uring for
that reason, for its disks too. That may be the cause of the stall above too,
which has not been tried again since. It is done with `SystemCallFilter=`, so a
drop-in of your own that lists the system calls to allow has to clear that
first, or systemd filters none:

```ini
[Service]
SystemCallFilter=
SystemCallFilter=@system-service
SystemCallFilter=~io_uring_setup
```

## Ephemeral VMs

`ephemeral = true` gives a VM a root that is new at every start, for jobs that
must not see what the last one left: a CI runner, for instance.

- What the guest writes goes to a throwaway layer beside the VM's disk, not to
  the disk, and is deleted when the VM stops. The disk is as the image built
  it for a VM that was ephemeral from the start; turned on later, it is as the
  VM last left it.
- Project and VM name together may be 32 characters at most. It takes disk space while the VM
  runs, as much as the guest has written.
- A guest that powers itself off is started again, with a new root, and on
  x86 so is one whose [kernel panics](#panics-watchdog--cpu).
  `spawnah down` and `systemctl stop` stop it and it stays stopped.
- A reboot inside the guest keeps what was written: only a power-off, a stop
  from the host or, on x86, a kernel panic that ends the VM as above gives a
  new root. A reset by the guest's watchdog is such a reboot: the guest comes
  back with the root, and the credentials, it had.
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
  however short its jobs. A guest whose kernel panics before it has reported
  is slowed the same way; without `healthy_status`, one that panics at every
  boot is started again each time, as one that powers off is.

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
   ^ vm.run1  refresh: image (ghcr.io/example/runner:main has moved, sha256:0f3c5a7be912 to sha256:9d41e6c0b85f) (a new disk from its next start; nothing is stopped)
```

`up` puts a disk built from the new image beside the VM's own, and the VM
changes over to it at its next start: when its guest next powers off, for a
VM that takes one job at a time. Nothing is stopped and nothing is asked,
since such a VM keeps nothing on its disk. The TPM's state and the firmware's
variables start afresh with the new disk.

`spawnah refresh` does only that part of a plan, the restart of a running
container whose image is all that has moved, and the writing of a network's or
VM's unit as a new version of spawnah has it, which restarts nothing. It leaves
the rest to `up`, so it is safe to run unattended. A timer keeps the VMs and
containers on the current image. The RPM and the system extension bring it, off
until it is enabled for a spec in `/etc/spawnah`, here `/etc/spawnah/lab.toml`:

```bash
sudo systemctl enable --now spawnah-refresh@lab.timer
```

- It runs every 15 minutes. `systemctl edit spawnah-refresh@lab.timer` changes
  that for one spec, and `systemctl edit spawnah-refresh@.timer` for all:

  ```ini
  [Timer]
  OnCalendar=
  OnCalendar=hourly
  ```
- `systemctl disable --now` turns it off. `systemctl stop` alone does not:
  systemd starts an enabled one again at once.
- Units of your own that do this, such as a `spawnah-refresh.timer`, go on as
  they were. Turn them off when you enable this one, or both look.
- With the binary alone, copy the files of
  [`packaging/systemd`](../packaging/systemd) to `/etc/systemd/system`. They
  run the `spawnah` in `/usr/local/bin` or `/usr/bin`; for one elsewhere,
  change `ExecStart=`.

A VM that keeps its disk is never touched by `refresh`: its guest [upgrades
itself](images.md#how-a-guest-upgrades-itself), or with `upgrade = "rebuild"`
it is replaced, which loses the disk and is `up`'s to do, with its question.

- The cached disk of the old image is removed once no VM on the host is
  copied from it, so a tag that moves often does not fill the disk.
- A VM changes over when it next starts, so one that never stops never does.
  A VM that is not running when the disk is put by is started on it,
  unless `down` or `stop` stopped it, with `--until-boot` or without:
  `refresh` leaves that one stopped, and `up` starts it.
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

## A larger disk

Raising `disk` keeps the VM's disk: `up` makes the file larger and restarts
the VM.

```
   ~ vm.web  update: disk (10G to 20G) (restarts the VM, disk kept)
```

- The guest sees a larger disk. Growing the partition and the file system on
  it is the guest's job. A stock fedora-bootc 45 has a service for it that
  runs at every boot, `bootc-generic-growpart.service`; it leaves a root on
  LVM or LUKS alone.
- An `up` that fails on the way leaves the change to be made by the next.
- A disk that is larger already, as a copy made from a larger file is, stays
  as it is.
- A smaller `disk`, or a change to an `install` key or the image beside the
  larger size, is a replace, with a new disk. So is any other size for an
  ephemeral VM, and for a VM last made by a spawnah too old to have
  recorded its spec in its unit.

## Data disks

`data = "20G"` gives a VM a second disk that outlives the first. It is kept
when the VM's disk is rebuilt for a new image or install option, and it is not thrown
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
- If that mount is late when the host boots, the VM waits for it and tries
  again, unless it has `restart = "never"`: start that one with
  `spawnah start`. Nothing is made in place of a disk that is not there: the
  VM does not start without it. A VM that an older spawnah made does the same
  from its next start once `up` or `refresh` has written its unit again.
- The disk is the file `/var/lib/storage/spawnah-PROJECT-NAME.volume`.

## UKIs

A VM can boot a unified kernel image, a `.efi` holding a kernel, its initrd
and its command line, with no disk at all:

```toml
[vm.appliance]
uki     = "/var/lib/images/appliance.efi"
console = "serial"
memory  = "2G"
```

- vmspawn boots the file under UEFI, read where it is at every start. A UKI
  whose root file system is in its own initrd runs from memory, and starts
  afresh each time.
- vmspawn needs a root file system for every VM, so spawnah gives it an empty
  directory, served by the host's `virtiofsd` (see [the
  requirements](requirements.md)), and vmspawn then adds `root=root
  rootfstype=virtiofs` to the kernel's command line. A UKI whose root is in
  its initrd never looks at it. With Secure Boot on, a signed UKI takes no
  arguments but its own.
- `up` keeps a sum of the file: a new one is a change, and restarts the VM.
  Write a new file beside the old and rename it over, so a start never reads
  half of one.
- `data`, `tpm`, `secure_boot` (with `secure_boot_vars`, for a UKI signed
  with your own keys), networks, `display`, `smbios` and `[vm.NAME.inject]`
  work as for any VM; the guest reads credentials as any systemd guest does. `disk`,
  `install`, `ephemeral` and `firmware = "bios"` are refused.
- The path is the host's, so the API refuses `uki` as it does `disk_from`.

## Machine identity

A guest can read what machine it is on from its firmware, as the files in
`/sys/class/dmi/id` or with `dmidecode`. An image that many VMs boot can find
out there which of them it is:

```toml
[vm.appliance1]
uki = "/var/lib/images/appliance.efi"

[vm.appliance1.smbios]
manufacturer = "Example"
product      = "Appliance"
serial       = "APPLIANCE1"
```

- The fields are `manufacturer`, `product`, `version`, `serial`, `sku` and
  `family`. One left out stays QEMU's.
- A value is at most 64 printable ASCII characters, without quotes,
  backslashes or commas, and with no space at either end.
- It is no place for a secret: the values are in the VM's unit and on QEMU's
  command line, which any user of the host can read.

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
  of it is shared with the VM. Raising `disk` later grows the VM's disk [as
  for any VM](#a-larger-disk).
- Once made, the VM's disk is its own. Changing the file changes nothing;
  `up --replace NAME` makes a new copy, losing what is on the VM's disk.
  Naming another file is a replace too.
- The guest has to boot as `systemd-vmspawn` runs it: with UEFI unless
  `firmware = "bios"`, from a virtio disk, with a virtio network card.
  Credentials take effect only in a guest that reads them: one with systemd,
  or an image that does so itself (see Guests without systemd below).
- `install` keys are refused: there is no image to install. There is no
  image to look up either, so `refresh` has nothing to do for the VM.
- A qcow2 file that reads another file, a backing file or an external data
  file, is refused: `up` runs as root, and would copy whatever that other
  file is into the VM, and a guest can write such a header into a raw disk
  of its own. Flatten such a file first, knowing what it reads:
  `qemu-img convert -O qcow2 IN.qcow2 FLAT.qcow2`. Other formats are refused.
- The copy needs room for the whole disk, holes kept as holes, and
  `qemu-img`, which comes with QEMU.

### Guests without systemd

A guest that does not run systemd, such as Alpine with OpenRC, needs a few
things of its image that a systemd guest has already:

- Something that acts on the ACPI power button, such as `acpid` (busybox has
  one). A stop asks the guest to power off by pressing it; a guest that
  ignores it is killed after 90 seconds, every time.
- A getty on `hvc0`: the console is a virtio console, so an image with a
  getty on `ttyS0` only shows nothing on `spawnah exec --console` past the
  boot loader. `console=hvc0` on the kernel command line adds the kernel's
  own messages.
- Something that reads what `inject` passes in, if it is to take effect.
  The credentials arrive as SMBIOS type 11 strings, which can be read
  without systemd from `/sys/firmware/dmi/entries/11-*/raw`; nothing in the
  guest applies them unless the image does.

### Imported disks

`spawnah import FILE` takes a raw or qcow2 file into spawnah's own store
and prints its digest. A VM names it with `disk_import` in place of
`disk_from`, so the spec holds no path:

```console
$ sudo spawnah import legacy.qcow2
sha256:3f2a…  2.1G
```

```toml
[vm.legacy]
disk_import = "sha256:3f2a…"
```

- The path may pass through no symbolic link, and must name a regular file
  with no other hard link; nothing else is opened. `--digest` and `--size`
  refuse a file that is not what was expected.
- Its format, raw or qcow2, is read from its header when it is taken in and
  kept with it; the copy is checked, so the file cannot change between the
  check and its use. A qcow2 that reads another file or is encrypted is
  refused, and so is a file that starts as another format, such as VMDK or
  VHD; qemu is never left to guess a format.
- Importing a file that is already there changes nothing.
- `plan` and `up` refuse a VM they would make from an import that is not
  there.
- `spawnah images` lists imports. `images prune` leaves them, since they
  cannot be made again; `images rm` removes one, never while a VM names it.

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
- Fedora Cloud 44, with selinux-policy 43.3, does not let systemd listen on
  the vsock, so its `sshd-vsock.socket` fails ("Permission denied", an AVC
  for `init_t` and `vsock_socket`), and `spawnah exec` falls back to typing
  at the console, which needs `inject.console_autologin = true`. A local
  policy module allowing `init_t self:vsock_socket listen` restores it.
  fedora-bootc 45 is not affected.
- A `nat` or `routed` network's traffic is forwarded by the host, through
  any firewall it has as well as spawnah's rules. Where firewalld runs with
  its nftables backend, each such network puts its bridge in firewalld's
  zone `spawnah` while it runs, and again, usually within a second or two,
  if firewalld forgets it. A bridge an admin has put in another zone is left there.
  - The zone, like libvirt's, lets on whatever the guests send, so they
    reach the outside, other interfaces of the host's and the guests of
    `routed` networks; spawnah's own rules then apply. To the host itself
    they may only ping, ask DHCP and DNS, and use SSH.
  - What may reach a `routed` network's guests from outside stays
    firewalld's to allow.
  - Without a package that installed the zone, spawnah writes it to
    `/etc/firewalld/zones` and reloads firewalld once, which drops changes
    made to firewalld without `--permanent`.
  - `spawnah check` says which zone each running network's bridge is in.
