# Export

`spawnah export` prints a spec as plain systemd configuration, so the same
networks, containers and VMs can run on a host without spawnah, but for
making a VM's disk before its first start. It reads only the spec: it starts,
loads and pulls nothing.

```bash
spawnah export -f lab.toml                 # every file, each after a line with its path
spawnah export -f lab.toml web db          # only these, and the networks they are on
spawnah export -f lab.toml -l role=web     # only the VMs and containers with the label
spawnah export -f lab.toml -o /tmp/lab     # write them under /tmp/lab/etc/systemd/...
```

To run the spec on this host:

```bash
sudo spawnah export -f lab.toml -o /
sudo systemctl daemon-reload
sudo networkctl reload                     # systemd-networkd must be running
sudo systemctl start vmspawn-lab-web systemd-nspawn@lab-db
```

With `-o DIR` the files are written under `DIR` at their paths on a host,
such as `DIR/etc/systemd/network/...`. A file that is there already is never
written over, and then nothing is written.

## Exporting again

`--replace`, with `-o`, brings the files up to date after a change to the
spec:

- It writes only over files an earlier export wrote for the same project.
  Each says on its first line what it was exported from, and on its second
  has a checksum. Where a file was edited since, is another project's or is
  not an export at all, nothing is written and the file is named. Remove it
  first, or keep your changes in a drop-in of your own. Files written by
  spawnah 0.15.0 have no checksum and count as edited: remove them once.
- When the whole project is exported, with no names, `-l` or `-e`, the files
  of guests and networks the spec no longer has are removed. An edited one
  is left, and named. Disks, roots and data disks are never removed.
- It says what it wrote, left unchanged and removed, and loads and restarts
  nothing: `systemctl daemon-reload`, `networkctl reload` and restarting
  what changed are yours to do. Stop and disable a guest before you take it
  out of the spec.
- A changed `image`, `disk`, `disk_from` or `data` does not change a disk or
  root that is there. To have one made again, stop the guest and remove it.

## Before the first start

Each guest's unit needs one that makes what it runs from, once:
`prepare-vmspawn-PROJECT-NAME.service` or
`prepare-nspawn-PROJECT-NAME.service`. It does nothing when the disk or root
is there, and never changes one that is. What it makes appears in place only
once whole, so a run that was cut off is simply done again.

- A container's root, `/var/lib/machines/PROJECT-NAME`, is unpacked from its
  image with podman and tar.
- A VM's disk, `/var/lib/vmspawn/PROJECT-NAME/disk.raw`, is made by the
  spawnah that exported the spec, as `up` makes one, so that spawnah must
  stay on the host until then. It needs podman for an `image`, and `qemu-img` for a
  `disk_from` or `disk_import`. Once the disk, and the data disk if it has
  one, are there the VM does not need spawnah again.
- A VM that boots a UKI has no disk, and only an empty directory is made.
- A data disk, in `/var/lib/storage`, is made empty. One there is left as it
  is, whatever its size. One that the VM had and that is gone is not made
  again, as its storage may only not be mounted: the VM does not start.
- **To keep the disk a VM has under spawnah**, stop the VM and copy
  `/var/lib/spawnah/PROJECT/vms/NAME` to `/var/lib/vmspawn/PROJECT-NAME`
  before its first start. It gets a new disk otherwise. Its data disk is the
  same file for both: never run the two at once.
- Pulling waits for `network-online.target`, and a disk may take minutes to
  build: `journalctl -fu prepare-vmspawn-PROJECT-NAME` shows how it goes. If
  it fails the guest is not started, nor tried again by itself: start it
  again once the cause is gone.

## What becomes what

| From the spec | To |
|---|---|
| A network | `/etc/systemd/network/10-BRIDGE.netdev`, a bridge of the same name, and `10-BRIDGE.network`: the gateway's address, networkd's DHCP server, `IPMasquerade=ipv4` for `nat`, `IPv4Forwarding=yes` for `routed` and `no` for `isolated`, no router or DNS servers for `isolated` or `default_route = false`, and a `[DHCPServerStaticLease]` for each card with an `ip`, with leases of 10 minutes. A `switch` is the bridge alone |
| A VM | `/etc/systemd/system/vmspawn-PROJECT-NAME.service`, running `systemd-vmspawn` with the VM's memory, processors, disk, TPM, firmware, data disk and credentials. Each card is a tap QEMU makes, as spawnah's are, and `/etc/systemd/network/10-TAP.network` has networkd put it on its bridge |
| A container | `/etc/systemd/nspawn/PROJECT-NAME.nspawn`, run by `systemd-nspawn@PROJECT-NAME.service`: its program, environment, directory, user, capabilities, binds and network. A drop-in, `systemd-nspawn@PROJECT-NAME.service.d/spawnah.conf`, has its memory and CPU limits, restart policy, credentials, `depends_on` and the commands that set its addresses |
| `isolate_guests` | `[Bridge] Isolated=yes` on each guest's port |
| Host paths a guest reads | `RequiresMountsFor=`, so that it waits for what they are on to be mounted |
| `depends_on` | `After=` on the other's unit: order only, as spawnah's |

- A VM's TPM and firmware variables are kept beside its disk.
- A VM's unit has a `/var/tmp` of its own, so a credential or other file it
  reads must not be under the host's `/var/tmp`.
- `systemd-vmspawn` needs `ssh-keygen` (openssh-clients) and, for a VM with
  a TPM, `swtpm_setup` (swtpm-tools) on the host.
- Nothing is enabled: each file says how, unless its VM or container has
  `autostart = false`.
- spawnah reads a container's program, environment, directory and user from
  the image as it unpacks it; export does not look at it, so only the spec's
  are in the `.nspawn` file. Copy the rest from `podman image inspect`.
- With `User=`, nspawn looks the user up inside the image with its own
  `getent`, which a busybox or distroless image may lack: then the
  container does not start.
- A container's addresses are set from the host once nspawn has started it,
  by `nsenter` and `ip`, so give it an `ip` on its network. Its program may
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
  host's other links and networks, credential commands, `inject.files`, `healthy_status`, and
  a new disk for an ephemeral VM whose image has moved. spawnah asks a VM to
  power off before its unit stops it; the exported unit leaves that to
  `systemd-vmspawn`.
