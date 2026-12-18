# Export

`spawnah export` prints a spec as plain systemd configuration, so the same
networks, containers and VMs can run on a host without spawnah. It reads
only the spec: it changes nothing on the host and pulls nothing.

```bash
spawnah export -f lab.toml                 # every file, each after a line with its path
spawnah export -f lab.toml web db          # only these, and the networks they are on
spawnah export -f lab.toml -l role=web     # only the VMs and containers with the label
spawnah export -f lab.toml -o /tmp/lab     # write them under /tmp/lab/etc/systemd/...
```

With `-o DIR` the files are written under `DIR` at their paths on a host,
such as `DIR/etc/systemd/network/...`, ready to copy to `/`. A file that is
there already is never written over, and then nothing is written.

| From the spec | To |
|---|---|
| A network | `/etc/systemd/network/10-BRIDGE.netdev`, a bridge of the same name, and `10-BRIDGE.network`: the gateway's address, networkd's DHCP server, `IPMasquerade=ipv4` for `nat`, `IPv4Forwarding=yes` for `routed` and `no` for `isolated`, no router or DNS servers for `isolated` or `default_route = false`, and a `[DHCPServerStaticLease]` for each card with an `ip`, with leases of 10 minutes. A `switch` is the bridge alone |
| A VM | `/etc/systemd/system/vmspawn-PROJECT-NAME.service`, running `systemd-vmspawn` with the VM's memory, processors, disk, TPM, firmware, data disk and credentials. Each card is a tap QEMU makes, as spawnah's are, and `/etc/systemd/network/10-TAP.network` has networkd put it on its bridge |
| A container | `/etc/systemd/nspawn/PROJECT-NAME.nspawn`, run by `systemd-nspawn@PROJECT-NAME.service`: its program, environment, directory, user, capabilities, binds and network. A drop-in, `systemd-nspawn@PROJECT-NAME.service.d/spawnah.conf`, has its memory and CPU limits, restart policy, credentials, `depends_on` and the commands that set its addresses |
| `isolate_guests` | `[Bridge] Isolated=yes` on each guest's port |
| `depends_on` | `After=` on the other's unit: order only, as spawnah's |

- A VM's disk goes in `/var/lib/vmspawn/PROJECT-NAME/disk.raw`, and its TPM
  and firmware variables beside it: copy them from spawnah's, in
  `/var/lib/spawnah/PROJECT/vms/NAME`. A data disk's volume, in
  `/var/lib/storage`, must exist already: spawnah's is there. A VM's unit has
  a `/var/tmp` of its own, so a credential or other file it reads must not be
  under the host's `/var/tmp`.
- `systemd-vmspawn` needs `ssh-keygen` (openssh-clients) and, for a VM with
  a TPM, `swtpm_setup` (swtpm-tools) on the host. A container's root goes in
  `/var/lib/machines/PROJECT-NAME`; the `.nspawn` file says how to put an
  image there with `podman export`.
- Nothing is enabled: each file says how, unless its VM or container has
  `autostart = false`.
- spawnah reads a container's program, environment, directory and user from
  the image as it unpacks it; export does not unpack it, so only the spec's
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
