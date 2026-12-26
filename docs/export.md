# Export

`spawnah export` writes a spec as plain systemd configuration, for a host that
does not have spawnah. Run it anywhere, on a workstation, in CI or in an image
build, and put only the files it makes on the host: none of them runs spawnah.
It starts, loads and pulls nothing.

```bash
spawnah export -f lab.toml                 # every file, each after a line with its path
spawnah export -f lab.toml web db          # only these, and the networks they are on
spawnah export -f lab.toml -l role=web     # only the VMs and containers with the label
spawnah export -f lab.toml -o out          # write them under out/etc/systemd/...
```

Then put them in the host's image:

```dockerfile
FROM quay.io/fedora/fedora-bootc:45
RUN dnf install -y podman systemd-container systemd-networkd qemu-kvm swtpm-tools openssh-clients qemu-img
COPY out/etc/ /etc/
```

or on a host there is, and boot it. The first start makes the disks and roots
the guests run from, and every guest comes up but those with
`autostart = false`. To start them without a boot:

```bash
systemctl daemon-reload
networkctl reload                          # if systemd-networkd is running already
systemctl start --no-block vmspawn-lab-web systemd-nspawn@lab-db
```

With `-o DIR` the files are written under `DIR` at their paths on a host. A
file that is there already is never written over, and then nothing is written.
Printed, a link is shown as the `ln -s` command that makes it.

## What the host needs

- systemd 262 or later with `systemd-nspawn`, `systemd-vmspawn` and
  `systemd-networkd`.
- For a container, a kernel whose overlayfs can be ID-mapped. With Fedora
  45's release kernel, 7.2.11, one does not start: "ID mapped mounts are
  apparently not available, sorry." 7.3.9 works.
- podman, and for a container tar and bash, for guests with an `image`; `qemu-img` for
  a `disk_from` that is a qcow2.
- For VMs, QEMU and its firmware, `ssh-keygen` (openssh-clients) and, for one
  with a TPM, `swtpm_setup` (swtpm-tools).
- `setpriv`, `nsenter` (util-linux), `ip` (iproute) and `machinectl` for a
  container on a network.
- The files the spec names: binds, credentials, a `disk_from`, a `uki`, its
  `secure_boot_vars`, `auth_file`. They are not looked at or copied: a warning
  lists those of each guest. Only an SSH key's file is read where you run
  export, and the key put in the unit.
- A file ending in `.cred` is tied to the host it was made on, or to its TPM:
  make it there, with `systemd-creds encrypt`.
- An image under `localhost/` in the podman of the host's root.

systemd-networkd need not be enabled: every guest on one of the spec's
networks starts it. Enable it if the host is to have its networks without a
guest. A firewall of the host's, such as firewalld, must let DHCP and DNS in
from the bridges.

The files are the same wherever export runs. They are for an x86-64 host
unless you say `--arch arm64`, which matters only for a VM with
`display = "vnc"`, or a serial console that logs in by itself. An address
that spawnah would derive from the host for a card on its bridge is derived
from the names alone, so put `mac` in the spec, as a warning says, if two
hosts on one network are to have the files.

`disk_import` is refused: the disk is in the store of the spawnah that
imported it. Put the disk file on the host and name it with `disk_from`.

A container with `env_files` is refused too: a `.nspawn` file could hold only
the values. Give it `credentials`, which are exported, or name the other
guests to export without it.

`ports` are not carried over, as networkd has no firewall: a warning names
each guest's, for DNAT rules of your own.

## Relative paths

`--base-dir DIR` says which directory on the host the spec's relative paths
start from. It changes only the paths in the files: the spec, and any SSH key
file it names, are still found from where the spec is.

```bash
spawnah export -f lab.toml --base-dir /etc/lab     # binds = ["data:/data"] is /etc/lab/data
```

Without it they start from the spec's directory where you run export, and `~`
is your home directory there, with a warning that says where each leads. `~`
is never taken from `--base-dir`: for a home directory on the host, write the
full path in the spec.

## In a container

Export needs only the binary, so each release from v0.16.0 also has an image
that holds nothing else. It needs no network, and any user who can read the
spec will do. Mount the spec's directory at `/work`, where it starts:

```bash
podman run --rm -v "$PWD":/work:Z ghcr.io/defrostediceman/spawnah export -f lab.toml --base-dir /etc/lab
```

Paths in the container mean nothing on the host, so there a relative path
without `--base-dir` is refused, and so is `~`. With `-o`, name a directory
under `/work`, or the files go with the container.

## Exporting again

`--replace`, with `-o`, brings the files up to date after a change to the
spec:

- It writes only over files an earlier export wrote for the same project.
  Each says on its first line what it was exported from, and on its second
  has a checksum. Where a file was edited since, is another project's or is
  not an export at all, nothing is written and the file is named. Remove it
  first, or keep your changes in a drop-in of your own. Files written by
  spawnah 0.15.0 have no checksum and count as edited: remove them once.
  Files of older exports, whose first line named the tool, count as
  export's still: the next export writes each again, with the first line
  it writes now, so expect a daemon-reload after it.
- When the whole project is exported, with no names, `-l` or `-e`, the files
  of guests and networks the spec no longer has are removed. An edited one
  is left, and named. Disks, roots and data disks are never removed. A
  removed container's `/run/systemd/nspawn/PROJECT-NAME.nspawn`, from its
  last start, goes too.
- It says what it wrote, left unchanged and removed, and loads and restarts
  nothing: `systemctl daemon-reload`, `networkctl reload` and restarting
  what changed are yours to do, on the host.
- A link is made, left or removed as a file is. One that leads elsewhere is
  named, and nothing is written. A container's link for which nothing else
  of export's is there may be yours: it is left, and named.
- A changed `image`, `disk`, `disk_from` or `data` does not change a disk or
  root that is there. To have one made again, stop the guest and remove it.
- A container's `.nspawn` file, as an export before the image's own values
  were read wrote, is removed even when the container alone is exported: it
  would be read in place of the settings its start makes. The root that
  export made has none of the image's values, and a note says so: stop the
  container, remove its root and start it again to have them.

## The first start

Each guest's unit needs one that makes what it runs from, once:
`prepare-vmspawn-PROJECT-NAME.service`, `prepare-data-PROJECT-NAME.service`
or `prepare-nspawn-PROJECT-NAME.service`. It does nothing when that is there,
and never changes it. What it makes appears in place only once whole, and a
run that was cut off is cleaned up after and done again.

- A container's root, `/var/lib/machines/PROJECT-NAME`, is unpacked from its
  image with podman and tar. Beside it, `/var/lib/machines/.PROJECT-NAME.image-config`
  keeps that image's entrypoint, command, environment, working directory and
  user, from `podman image inspect`, readable by root alone, as an image may
  hold a secret in its environment. It is written just before the root
  appears, so it is always the root's own: one left from an older root is
  replaced when the root is made again.
- A VM's disk, `/var/lib/vmspawn/PROJECT-NAME/disk.raw`, is made with
  `bootc install` in its image, as `up` makes one, or copied from its
  `disk_from`. Each VM builds its own: there is no cache to share.
- A VM that boots a UKI has no disk, and only an empty directory is made.
- A data disk, in `/var/lib/storage`, is made empty. One there is left as it
  is, whatever its size. One that the VM had and that is gone is not made
  again, as its storage may only not be mounted: the VM waits for it. To give
  it a new one, remove `data-disk` beside its disk.
- **To keep the disk a VM has under spawnah**, stop the VM and copy
  `/var/lib/spawnah/PROJECT/vms/NAME` to `/var/lib/vmspawn/PROJECT-NAME`
  before its first start. It gets a new disk otherwise. Its data disk is the
  same file for both: never run the two at once.
- If it fails, with the registry down or the like, it is tried again by itself
  after 30 seconds, and then less often, up to every five minutes. The guest
  waits for it, and so does `multi-user.target` at boot: what is ordered after
  that waits too. `journalctl -fu prepare-vmspawn-PROJECT-NAME` shows how it
  goes.
- A pull that has not ended after two hours is stopped and tried again, with
  the layers it has finished.
- A power cut during a pull can damage podman's own storage, and each pull then
  fails with `unknown layer`. `podman system check --quick --repair`, as root,
  mends it, and the next try goes on. It is not run for you, as it removes
  damaged images and layers of everything on the host that uses podman.
- Only a pull waits for `network-online.target`. Once the disk or root is
  there, a start needs no network.

A guest also waits for the mounts its files are on. If one is missing, its
start fails after about ten seconds and is tried again as its `restart` says,
so with `restart = "never"` it stays down.

## What becomes what

| From the spec | To |
|---|---|
| A network | `/etc/systemd/network/10-BRIDGE.netdev`, a bridge of the same name, and `10-BRIDGE.network`: the gateway's address, networkd's DHCP server, `IPMasquerade=ipv4` for `nat`, `IPv4Forwarding=yes` for `routed` and `no` for `isolated`, no router or DNS servers for `isolated` or `default_route = false`, and a `[DHCPServerStaticLease]` for each card with an `ip`, with leases of 10 minutes. A `switch` is the bridge alone |
| A VM | `/etc/systemd/system/vmspawn-PROJECT-NAME.service`, running `systemd-vmspawn` with the VM's memory, processors, disk, TPM, firmware, data disk and credentials. Each card is a tap QEMU makes, as spawnah's are, and `/etc/systemd/network/10-TAP.network` has networkd put it on its bridge |
| A container | `/etc/systemd/nspawn/PROJECT-NAME.nspawn.in`, its capabilities, binds and network, from which each start of `systemd-nspawn@PROJECT-NAME.service` makes `/run/systemd/nspawn/PROJECT-NAME.nspawn`, with its program, environment, directory and user. A drop-in, `systemd-nspawn@PROJECT-NAME.service.d/spawnah.conf`, has its memory and CPU limits, restart policy, credentials, `depends_on`, the command that makes its settings, the commands that set its addresses, and a wait until it can be stopped |
| `isolate_guests` | `[Bridge] Isolated=yes` on each guest's port |
| Host paths a guest reads | `WantsMountsFor=`, and a command that fails while one of those mounts is missing. Paths under `/srv`, `/mnt`, `/home`, `/opt` and `/root` are there under `/var` too, where they are on an image-based host |
| `autostart` | A link in `multi-user.target.wants`, as `systemctl enable` makes, and a file in `/etc/systemd/system-preset` that has a first boot leave it there |
| `depends_on` | `After=` on the other's unit: order only, as spawnah's |

- A VM's TPM and firmware variables are kept beside its disk.
- A VM's unit has a `/var/tmp` of its own, so a credential or other file it
  reads must not be under the host's `/var/tmp`.
- A container runs the image's own program, environment, directory and user
  where the spec gives none, put together as `up` does (see
  [containers.md](containers.md)). They are known only once the image is
  unpacked, and a `.nspawn` file cannot take them from elsewhere, so a bash
  script in the drop-in's `ExecStartPre=` makes the container's settings at
  each start: the `.nspawn.in` file, then `Environment=`, `WorkingDirectory=`,
  `User=` and `Parameters=` from the root's `.image-config` file and the spec.
  nspawn itself is started as the template says, or with the credentials.
- nspawn reads only the first `NAME.nspawn` it finds, in
  `/etc/systemd/nspawn`, then `/run/systemd/nspawn`, then beside the root,
  and takes the program from the file that gives its `Boot=` or
  `ProcessTwo=`. So an `/etc/systemd/nspawn/PROJECT-NAME.nspawn`, as an older
  export wrote, stops the start, saying so: `--replace` removes the one it
  wrote. To change a setting, edit the `.nspawn.in` file, or the spec.
- A value from the image or the spec that a `.nspawn` file cannot hold, with
  both kinds of quote, or a control character but a tab in an environment's
  value, stops the start, or the export, naming it and where it is from. Set
  such a variable in the spec's `env` instead, or the program with an
  `entrypoint` and `command`, or use `up`. A directory and a user are
  written whole, so only a control character stops them, and also a quote
  or a backslash in a user, which nspawn would ignore and run the program as
  root, and a directory ending in a backslash.
- The settings made at a start begin with the `.nspawn.in` file's first
  line and say what they are made from: a change to them goes at the next
  start.
- A root made by an older export has no `.image-config` file, and runs with
  the spec's values alone, with a note in its journal. To have it made, stop
  the container, remove its root and start it again.
- nspawn looks any user but root up inside the image with its own `getent`,
  which a busybox or distroless image may lack: then the start fails, saying
  so, as `up` refuses it. `user = "root"` overrides an image's user.
- A container's addresses are set from the host once nspawn has started it,
  by `nsenter` and `ip`, under `setpriv` for SELinux, so give it an `ip` on its network. Its program may
  start before they are set, and find no address or route for a moment:
  spawnah sets them before it starts. nspawn gives a container one bridge,
  so it is on its first network only.
- networkd gives a reserved address to the first client ID that takes it. A
  guest whose ID changes, with a new machine-id, as an ephemeral VM or after
  a reinstall, gets none until that lease ends, up to 10 minutes, or its
  file in `/var/lib/systemd/network/dhcp-server-lease/` is deleted.
- What only spawnah does is left out, with a warning on standard error
  naming the resource and the setting: the guard that holds each guest to
  its addresses, the firewall that keeps an `isolated` network's guests
  from the host (networkd keeps them in only by not forwarding), the
  firewall that drops new connections to a `nat` network's guests from the
  host's other links and networks, `block`, credential commands, `inject.files`, `healthy_status`, and
  a new disk for a VM whose image has moved, ephemeral or with `upgrade =
  "rebuild"`; a guest that runs `bootc upgrade` still does. spawnah asks a VM to
  power off before its unit stops it; the exported unit leaves that to
  `systemd-vmspawn`.
