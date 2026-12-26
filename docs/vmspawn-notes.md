# systemd-vmspawn behaviour, as measured

What spawnah relies on today, and findings kept for features that are planned. Sections for planned features say so.

Checked by hand on Fedora 45, systemd 262.1, bootc 1.17.1, with `quay.io/fedora/fedora-bootc:45`.

## Disk build

- `bootc install to-disk --via-loopback --generic-image --wipe <file>` fails on the stock Fedora image with "No install configuration found, and no filesystem specified". `--filesystem xfs` is required.
- A 10G sparse disk takes about 2G of real space after install.

## Running a VM as a service

- `--keep-unit` reuses the service's unit instead of registering a new scope.
- `--network-tap` creates a tap named `vt-<machine>`, down and with no master. The tap's own MAC changes on every start; the guest's NIC MAC is stable across restarts.
- `--tpm=yes --tpm-state=<dir>` starts swtpm with state in `<dir>`; the guest sees `/dev/tpm0` and the state survives restarts.
- `--load-credential=ssh.authorized_keys.root:<file>` gives working root SSH on fedora-bootc with no change to the disk.
- `--load-credential=system.hostname:<file>` sets the hostname, but only if the file has no trailing newline; with one, systemd logs the hostname as invalid and ignores it.
- vmspawn 262.1 copies the credentials of a VM into one directory under `/var/tmp`, mode 0700, and gives QEMU the path of each (`-smbios type=11,path=...`). The values are not on QEMU's command line, and the directory is removed when the VM stops.
- The path `/var/tmp/vmspawn-smbios-XXXXXX` is fixed: `$TMPDIR` does not move it. A vmspawn that is killed leaves the directory, credentials and all. `TemporaryFileSystem=/var/tmp` on the unit gives vmspawn a `/var/tmp` of its own in memory; nothing reaches the host's, and nothing is left after a kill. The TPM, the tap, an ephemeral root and a `--bind-volume` all work inside it. systemd caps such a tmpfs at a tenth of RAM, and gives each `ExecStartPre=` command a fresh one of its own.
- `LoadCredentialEncrypted=NAME:FILE` on a unit decrypts a `systemd-creds` file into the unit's credentials directory (`%d`, `$CREDENTIALS_DIRECTORY`), where the unit's `ExecStartPre=` commands see it too. A file encrypted under another name, or one that is not encrypted, fails the start with status 243/CREDENTIALS. `systemd-creds decrypt` checks the name against the file's own unless given `--name=`, and needs root. A host with no TPM encrypts with the key in `/var/lib/systemd/credential.secret`.

## Console

- `--console=headless` gives the VM no console device at all, and `machinectl login` and `machinectl shell` do not support VMs ("Operation not supported").
- `--console=interactive` on a pseudo-terminal carries the firmware, the boot loader and a getty on `hvc0`. spawnah runs vmspawn on a pseudo-terminal of its own for that reason.
- In this mode vmspawn kills the VM when it reads Ctrl-] three times within a second, so spawnah never passes that byte on.
- The `agetty.autologin` credential does not work on fedora-bootc 45: the guest's SELinux policy denies agetty reading the credential file. A drop-in for `serial-getty@hvc0.service`, passed as the `systemd.unit-dropin.serial-getty@hvc0.service` credential and adding `--autologin root`, does.

## Guest kernel panic

- A fedora-bootc 45 guest has `kernel.panic = 0`: after a panic it halts. The unit stays active, vmspawn's `Describe` still says running, and nothing on the host notices.
- Stopping a VM in that state takes the full power-off timeout (90 seconds) before systemd kills it.
- With `kernel.panic = 10`, and no `pvpanic` device, the guest reboots inside the same vmspawn process and the unit stays active throughout. The `sysctl.extra` credential sets it at boot without changing the image.
- vmspawn 262.2 gives QEMU none of `-no-shutdown`, `-no-reboot` and `-action`, so what QEMU does on a panic it is told of is its default: end.
- Measured with QEMU 11.1.3 by itself, on the q35 machine vmspawn asks for, not under vmspawn: a guest with the Fedora 45 kernel, `pvpanic` and `pvpanic-mmio` loaded, that panics by sysrq. With `-device pvpanic` QEMU exits 0 at the panic, under UEFI and BIOS, and with `panic=2` on the kernel's command line too, before the guest reboots. Without the device, or with the drivers not loaded, QEMU was still running after 25 seconds.
- `-device pvpanic-pci` does nothing there: that kernel is built without `CONFIG_PVPANIC_PCI`.
- Under vmspawn 262.2, with `-device pvpanic` in `SYSTEMD_VMSPAWN_QEMU_EXTRA` and the same kernel and drivers in a small initrd, vmspawn exited 0 six seconds after it was started, the guest having panicked by sysrq. Without the device it was still running after 45 seconds.
- A QEMU that lacks a device it is asked for exits 1 at once: `'NAME' is not a valid device model name`. Asked for `pvpanic` twice, it exits 1 too: `duplicate fw_cfg file name`.
- `qemu-kvm -device pvpanic,help` lists the device's options on standard output, in 50 ms once QEMU is in the page cache, and starts no machine. For a device QEMU lacks it also exits 0, with nothing on standard output and `Device 'NAME' not found` on standard error.
- vmspawn runs the first it finds of `qemu` and `qemu-kvm` in `$PATH`, then `/usr/libexec/qemu-kvm` (read off its binary, not tried), then `qemu-system-ARCH`.

## Runtime directory

- With `RuntimeDirectory=` on its unit, vmspawn takes `$RUNTIME_DIRECTORY` as the parent of its own runtime directory and puts its control socket in `<machine>/control` under it instead of under `/run/systemd/vmspawn`. spawnah clears the variable before starting vmspawn, so the socket stays where the power-off expects it, except for an ephemeral VM (below).

## Several network cards

- `SYSTEMD_VMSPAWN_QEMU_EXTRA` is split like a shell command line and added to QEMU's: `-netdev tap,id=N,ifname=TAP,script=no,downscript=no -device virtio-net-pci,netdev=N,mac=MAC,addr=0xS.F` gives a card whose tap QEMU makes, down and with no master, and removes when it exits. spawnah makes every card so, vmspawn's `--network-tap` none; without it vmspawn passes `-nic none`.
- vmspawn's own devices: virtio devices at 0x01 to 0x03 and root ports packed from 0x10, everything else hot-plugged behind those. Cards at 0x0c to 0x0e clear them. A fedora-bootc 45 guest names them `enp0s12f0` and on.
- Before spawnah placed them, a guest named the extra cards `enp0sN` and vmspawn's `enp2s0`, and a machine took 26 cards on its root bus, the 26th making QEMU exit at start with vmspawn saying only that the QMP connection dropped.

## Secure Boot

- `--secure-boot=yes` alone only selects firmware capable of Secure Boot. With no keys enrolled the guest boots in setup mode (`Secure Boot: disabled (setup)`), enforcing nothing.
- Adding `--firmware-features=enrolled-keys` selects firmware with the vendor keys enrolled; fedora-bootc 45 then boots with `SecureBoot enabled`.
- The firmware's variables are kept in a file next to the disk by default. Variables made for one mode carry over to the other, so spawnah names the file by mode with `--efi-nvram-state=`.
- `--efi-nvram-template=` names the file the variables start as a copy of, used only when the state file is not there yet. With `--secure-boot=yes` and no `enrolled-keys` feature vmspawn picks firmware with an empty variable store (4M, qcow2 on Fedora 45), and the template must be in that format. Given the distribution's enrolled variables as the template the guest boots with `SecureBoot` 1 and `SetupMode` 0; given the empty ones, `SecureBoot` 0 and `SetupMode` 1.

## Unit dependencies

- A VM's unit has `Requires=` on its network's unit. When that network's service dies and `Restart=on-failure` brings it back, systemd restarts every VM that requires it. `RestartMode=direct` on the network's service stops that: the VMs keep running, and stay connected because the restarted daemon adopts the existing bridge.

## Stopping

- Stopping the unit (SIGTERM to vmspawn, with or without `KillMode=mixed`) hard-kills QEMU in well under a second. vmspawn first tries a guest shutdown over SSH on vsock, which fails on fedora-bootc 45: the guest's SELinux policy denies systemd listening on a vsock socket, so `sshd-vsock.socket` never starts.
- A clean shutdown is available on vmspawn's varlink control socket, `/run/systemd/vmspawn/<machine>/control`: `io.systemd.MachineInstance.PowerOff`. The guest journal shows an orderly shutdown and the unit exits by itself. So VM units use an `ExecStop=` that calls it.
- The control socket is new in systemd 261: 258 to 260 have none, and no QMP connection of their own, so a stop there cuts the guest's power. `ExecStop=` also runs after a VM has gone by itself; systemd sets `$MAINPID` for it only while the main process is there, which tells the two apart.
- The same interface has `Terminate`, `Reboot`, `Pause`, `Resume`, `Describe`, and `AddStorage` / `RemoveStorage` / `ReplaceStorage` for attaching disks to a running VM.

## Firewall

- With firewalld running (default zone `public`), a hand-made bridge is in no zone, and DHCP requests from the guest reach the bridge but are dropped before a DHCP server listening on a UDP socket.
- A packet socket on the bridge sees the requests before the packet filter does, so spawnah's DHCP server uses one and needs nothing from firewalld.

## Address protection

- Rules in a network's own `inet` table never see a frame that goes from one guest to another: the bridge forwards it without routing it. Holding a guest to its addresses takes a table in the `bridge` family, hooked at prerouting, matching on the port the frame came in by.
- A VM's tap is named after its machine, so the rules name the port before the tap exists and still hold when an ephemeral VM's tap is made again.
- udev gives a new veth a MAC of its own choosing a moment after it appears, so a test that reads a veth's MAC at once reads one that is about to change.
- In those rules `meta protocol` is the protocol after the kernel has taken an outer VLAN tag off, so a rule to drop tagged frames has to read the type from the frame itself (`ether type`), for both 802.1Q and 802.1ad.
- Frames to the link-local group addresses (`01:80:c2:00:00:0x`) do not pass the prerouting hook, yet the bridge learns the sender's port from them. `no_linklocal_learn` on the bridge stops that.
- A DHCP message names its client in a field of its own (`chaddr`, 36 bytes into the UDP header), which nothing ties to the frame's source MAC: a release in another client's name is otherwise accepted.
- Frames between two ports of a bridge pass the bridge family's forward hook, the host's own traffic does not: a rule there that drops tap to tap (`iifname "vt-*" oifname "vt-*"`) keeps guests apart and leaves each its way to the host. Guests could still reach each other through the host's routing, out of the bridge they came in by, which a rule in the network's `inet` table has to stop.
- A VM given `bridge = "virbr0"`, a bridge libvirt made for its `default` network, has its tap attached there, takes an address from libvirt's own DHCP server under its stable MAC (so a reservation in libvirt's network by MAC holds), and reaches the gateway and the outside. Destroying the VM leaves the bridge, libvirt's network and the host's nftables tables as they were. So VMs can move from libvirt to spawnah one at a time on the network they are already on.
- NetworkManager 1.58.1 drops a tap it did not attach itself whenever it activates a bridge's connection again. `nmcli con up br0` on a bridge that is up keeps the bridge, with its index, and leaves the tap up with no master; `con down` or `dev disconnect`, then `con up`, removes the bridge and makes another. `nmcli dev reapply br0` leaves the tap where it is.

## Image digests

All of this is in use. Measured on `quay.io/fedora/fedora-bootc:45` with podman 6.1.3 and skopeo 1.24.1.

- A multi-arch tag has two digests. The index digest is what `bootc install` prints, what the registry returns for the tag and what `skopeo inspect` reports. The platform manifest digest is what `podman image inspect --format {{.Digest}}` reports after a pull, and what spawnah keys its disk cache on.
- When a tag moves the index digest always changes. The platform digest changes only if that architecture's build changed, so it is the right cache key, beside the image's name, which the installed guest follows for its updates.
- The platform digest can be had without pulling, in about 0.7 seconds: read the tag's raw manifest, and if it is an index take the entry for this OS and architecture; otherwise hash the raw bytes. `podman manifest inspect` returns the index but re-serialises it, so its output must not be hashed.
- `podman manifest inspect` refuses an image that is not an index ("Treating single images as manifest lists is not implemented"), so it cannot answer for every image. spawnah asks the registry itself.
- Registry credentials are looked up in `$REGISTRY_AUTH_FILE`, then `$XDG_RUNTIME_DIR/containers/auth.json`, then `~/.config/containers/auth.json`. Root under `sudo` reads `/run/user/0/containers/auth.json`; a systemd service has no `XDG_RUNTIME_DIR` and reads `/run/containers/0/auth.json`. A user's `podman login` is therefore not seen by `sudo spawnah`.
- `podman pull --policy=newer` (podman 6.1.3) exits 0, silently, for any image with a copy in local storage whose pull fails: one that is only local, an unreachable registry, a refused login, an unknown repository. The default policy fails all of them. With no local copy it fails as the default does. A copy the registry has a newer version of is replaced when the registry answers.

## Ephemeral root with a persistent data disk

Both are built. Measured on systemd 262.1 with Fedora Cloud Base 45, CentOS Stream 10 bootc and fedora-bootc 45 images.

- `--ephemeral` puts a throwaway layer over `--image` and never writes the image: its content and modification time are unchanged after any run. Two VMs can run from one image file at once.
- The layer is an unlinked file in vmspawn's runtime directory, which is `/run/systemd/vmspawn/<machine>` and so in memory: a guest that wrote 1 GiB took 1 GiB of a host with no swap. There is no flag for another place, but vmspawn takes `$RUNTIME_DIRECTORY` as the parent of that directory. spawnah sets it to `run` in the VM's own directory, and looks for the control socket there too.
- The layer's space is returned when vmspawn exits, however it exits. A vmspawn that is killed leaves the rest of its runtime directory, which spawnah empties at the next start.
- A guest that powers off makes vmspawn exit 0. A guest that reboots, or panics with `kernel.panic` set and no `pvpanic` device, restarts inside the same vmspawn and keeps the layer: only a new vmspawn gives a new root.
- With `Restart=always` a guest that powers off 30 seconds after boot is restarted for ever; systemd's start limit (5 starts in 10 seconds) only catches a vmspawn that fails at once.
- Measured over an hour with spawnah's own units, on two ephemeral fedora-bootc 45 VMs whose guest ran a 10-second job and powered off: 129 restarts without a credential command and 108 with one, every one with a new root and, where there was a command, a new token. A cycle took 28 seconds on average without the command's 5-second wait and 34 with it; the guest was up 8 to 25 seconds before its job started. The most starts in any ten minutes was 25.
- In that run the data disk was formatted and mounted by a line in the guest's fstab naming `/dev/vdb` with `x-systemd.makefs`. Mounting by label on a first boot was not tried: an unformatted disk has no label to be found by.
- systemd's own back-off (`RestartSteps=`, `RestartMaxDelaySec=`) counts every automatic restart and only starts again from a manual start, so it would slow a healthy VM that powers off after each job as much as a failing one. Its start limit counts good starts and failed ones alike, and a command that hangs for half a minute never reaches it. spawnah slows a troubled credential command down itself.
- `TimeoutStartSec=` is allowed to each `ExecStartPre=` command by itself, not to all of them together. `systemctl start` on a unit whose `ExecStartPre=` is running joins that start and waits for it.
- A unit systemd gave up on with `start-limit-hit` refuses `systemctl start` until `systemctl reset-failed`.
- TPM state (`--tpm-state=`) and firmware variables (`--efi-nvram-state=`) persist across ephemeral boots.
- Without `--keep-unit` QEMU moves itself into `machine.slice/machine-<name>.scope`, and a limit on the VM's unit does not cover the guest. With it, as spawnah runs vmspawn, QEMU stays in the unit's control group.
- `--ephemeral` refuses `--extra-drive=`, but works with `--bind-volume=fs:NAME`. The root is overlaid and discarded at exit; the volume is attached raw, without an overlay, and is there from early boot, so the guest's fstab can use it.
- The `fs` storage provider is socket-activated and serves `/var/lib/storage/NAME.volume`, which may be a file, a directory or a symlink to either.
- Pass `:read-only=no` (`--bind-volume=fs:NAME::read-only=no`). With the default, a volume the provider cannot write to (SELinux denies it for files outside `var_lib_t`) is attached read-only without an error and the guest's writes are lost.
- Pass `create=open` as well (`read-only=no,create=open`). By default the storage provider makes a volume that is not there, as a directory, which vmspawn then refuses. With it the provider answers `NoSuchVolume` and makes nothing.
- The guest sees the volume as its second virtio disk with no serial number, so it has nothing to find the disk by until it has a filesystem label.
- The provider makes `/var/lib/storage` if it is missing; a directory spawnah makes there first gets the same `var_lib_t` label and works.
- A volume attached at boot cannot be removed while the VM runs.
- Hot-attach through the control socket's `AddStorage` takes a file descriptor and works for `virtio-scsi` only; `virtio-blk` and `nvme` fail with "Bus 'pcie.0' does not support hotplugging". A hot-attached disk is gone when vmspawn exits.
- Cloning a base disk by reflink needs XFS or btrfs under spawnah's data directory. On ext4 the clone is a sparse copy: about 2 seconds for a 5 GiB image holding 750 MiB.

## Other bootc images

Checked by hand with vmspawn 262.1, using the flags and credentials spawnah uses, not through spawnah itself.

| Image | Guest |
|---|---|
| `quay.io/centos-bootc/centos-bootc` (stream 10) | kernel 6.12, systemd 257 |
| `quay.io/almalinuxorg/almalinux-bootc:10-kitten` | kernel 6.12, systemd 257 |

Both install with `bootc install to-disk`, boot through grub, and boot with Secure Boot off and enforced. All four credentials take effect: root SSH keys, hostname, the panic sysctl and the console autologin drop-in.

Differences from Fedora 45:

- The guest's SELinux policy does not block `agetty` autologin or SSH over vsock. spawnah's drop-in and varlink power-off work on all three, so nothing changes.
- The kernel command line has no `console=`, so kernel messages do not reach `hvc0`. The console shows grub and the login prompt only.

Two things to keep true:

- The firmware variables file carries the Secure Boot mode. A disk first booted with Secure Boot off and then started with it on reuses the old file and comes up in setup mode. spawnah names the file by mode; a mode change must never reuse the other mode's file.
- `bootc install` with `--pid=host` runs podman against the host's default image store. A separate store needs `CONTAINERS_STORAGE_CONF` pointing at a file that sets `graphroot` and `runroot`. This matters only if spawnah ever keeps its own store.
- `--filesystem ext4` and `--karg=` work on stock fedora-bootc 45: the root is ext4 and the arguments are on the kernel's command line. `--composefs-backend --bootloader systemd` fails there, because the image carries no systemd-boot (`/usr/lib/systemd/boot/efi`); it needs an image built for it.
- SSH over vsock (`ssh root@machine/NAME`) is refused on fedora-bootc 45, whose SELinux policy stops the guest's vsock listener; it works on the CentOS Stream 10 and AlmaLinux 10 images.
