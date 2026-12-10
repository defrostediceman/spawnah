# Local API

The interface is
[`api/io.spawnah.Project.varlink`](../api/io.spawnah.Project.varlink).
`GetInfo`'s `capabilities` say what a host serves; any change to the
interface that could break a caller comes with a new `api_version`, and a
method or field that is only added does not.

The API lets a local program that is not root plan and apply whole projects,
and run the commands spawnah has, within limits set by root. It takes a
project's whole spec, as a file does. It is another way to hand spawnah a
spec, not a second way to change resources.

## Socket

- Varlink, systemd's IPC, on `/run/spawnah/io.spawnah.Project`.
- Socket-activated: one service runs for each connection, while it lasts.
  `spawnah api enable` installs and starts the socket; `spawnah api disable`
  removes it.
- Callers are identified by `SO_PEERCRED`. A caller with no policy file is
  refused, and its connection closed at its first refusal, or after 10
  seconds.
- A connection that sends nothing for 5 minutes, or reads no reply for a
  minute, is closed. A call is at most 1 MiB, and one user may hold 8
  connections.
- Something that fails on the host, not in the call, is `HostError`; the
  host's journal says what.

## Policy

One file per client in `/etc/spawnah/api/`, such as `lab.toml`:

```toml
uid            = 1001         # who the client is
namespaces     = "lab-"       # the namespaces it may use start with this
project_prefix = "lb"         # its projects are named lb0, lb1, ...
images         = ["quay.io/fedora/", "ghcr.io/example/lab/"]
import_dir     = "/srv/lab/imports"

[ceilings]                    # across all of its namespaces
vms      = 40
cpus     = 64
memory   = "128G"
disk     = "2T"               # disks and data disks
networks = 32

[capture]                     # leave it out to allow no capture
max_seconds = 600             # each capture, at most; up to a day
max_bytes   = "1G"
at_once     = 2               # captures running together, 8 at most; 1 if not given
```

- The files and the directory must be root's, and writable by nobody else.
- `images` lists the repositories, each ending in `/`, that the client's VMs
  may boot. spawnah installs an image's disk by running the image as root
  with the host's devices, so list only images trusted as root is: a client
  that can push to one of them can run anything on the host.
- Each namespace gets a project of its own, named by `project_prefix` and a
  number. `project_prefix` is 1 to 4 letters and may not overlap another
  client's. Keep the prefix and VM names short: a VM with a network card
  needs project and VM name together within 11 characters.
- The ceilings protect the host. A client keeps its own quotas for its own
  users.

## What is refused

A spec sent through the API has only networks and VMs, and only keys that
name no host path and run no command of the client's on the host. Refused:
- containers, `project` and `auth_file`;
- credentials, credential commands, secrets and files;
- host bridges, `bridge` or a card's;
- `disk_from` and `secure_boot_vars`;
- an SSH key given as a file, not written out;
- an image that is not a registry's, named in full, such as
  `oci-archive:` or `localhost/`, or not in the policy's `images`;
- `null` for any key: leave it out instead;
- a network whose bridge name, a short hash of the project's and the
  network's names, is another project's network's: give it another name.

A VM's disk comes from an image in the policy's `images`, or from
`disk_import`, which must name a digest this same client imported.

## Revisions

A revision describes what is on the host: a hash of what each of the
project's units records of its spec, its disk and its image. Beside the
project, the service keeps the namespace it is for and the spec last
applied, for `List` and `Get`.

- A namespace with nothing in it has the revision `""`. Call `Plan` or `List`
  first; the first `Apply` passes `""`.
- `Plan` checks `expected_revision` when given, and `Apply` always, against
  the host's revision now; `Apply` under a lock, so a client's changes are
  made one at a time, a second waiting for the first. A mismatch is
  `RevisionConflict`, with the current revision.
- `Apply` returns the revision afterwards, also when some resources failed.
  Then `complete` is false and `errors` names them. Retry with the returned
  revision.
- If the reply was lost, `List` returns the revision and `complete`, which
  is false while the host differs from the spec last applied.
- A caller that disconnects, or sends nothing, never means "delete".
- `Apply` of a spec with nothing in it, to a namespace with something in it,
  is `InvalidSpec`: `Destroy` is for that, and forgets the namespace.
- `Apply`, `Reset` or `Destroy` that would lose data without
  `allow_data_loss` is `DataLossRefused`, naming the resources.
- `List` is not paged: the policy's ceilings bound its size.

## Imports

`ImportDisk(name)` copies a file from beneath the client's import directory
into the disk store, and returns its digest, size and format for
`disk_import`. Importing a stored digest again gives the same answer.

- `name` is a relative path that must stay beneath the import directory.
- The service opens the file with the caller's own uid, gid and groups, as
  its process has them, so the kernel checks that the caller may read it.
  (`spawnah import` on the command line runs as root.)
- A symbolic link anywhere in the path, a file with more than one hard link,
  or anything but a regular file is refused.
- Only raw and qcow2. The format is recorded at import. A raw file that starts
  with another format's header is refused, as is a qcow2 with a backing file,
  an external data file, encryption or features spawnah does not know.
- With `expected_digest` or `expected_size`, a file that does not match is
  refused.
- A file that changes size while it is copied is refused.
- A disk whose size, as the guest sees it, is over the client's `disk`
  ceiling is `CeilingExceeded`. A VM made from an import counts as the larger
  of its `disk` and the import.
- A VM may name only a digest its own client imported. `spawnah images rm`
  removes an import for every client.

## Watch and the console

- `Watch`, called with `more`, sends each resource's state now, then each
  change of its state or its spec, until the caller hangs up. It looks
  every 2 seconds. A resource that goes has the state `removed`; a
  namespace with nothing in it sends nothing until something is made.
- `AttachConsole`, called with `upgrade`, makes the connection the VM's
  serial console once it has its reply: raw bytes, starting with up to
  64 KiB of what the VM last printed. Several callers may attach; with
  `read_only`, what a caller sends is not passed on. The first lines are
  `systemd-vmspawn`'s own, which name the VM's disk on the host.
- A console ends when either side closes, so a caller that only reads must
  still keep its side open.
- A `Watch`, console or agent channel lasts as long as the caller keeps it,
  within the 8 connections a user may hold and the 64 all users share.

## The agent channel

`AttachChannel(namespace, name)`, called with `upgrade`, makes the connection
a channel to a program in the guest once it has its reply: raw bytes to and
from `/dev/virtio-ports/io.spawnah.agent` there. [What the guest
sees](vms.md#a-channel-to-an-agent-in-the-guest) says what a protocol over it
must allow for.

- The VM needs `agent_channel = true` in its spec, applied; otherwise, or if
  it is not running, it is `InvalidSpec`.
- One caller has a VM's channel at a time; another gets `ChannelBusy`.
- The reply says that the VM is running, not that anything in the guest has
  the port open.
- The channel ends when either side closes it, or when the VM stops. A caller
  that only reads must still keep its side open.
- A guest whose agent is not reading holds up what a caller sends once some
  is waiting, so a caller needs a time limit of its own.

## Capturing a network

`CaptureNetwork(namespace, network)`, called with `upgrade`, makes the
connection a pcap stream of what crosses the network's bridge once it has its
reply: frames between its guests as well as those to and from the host, VLAN
tags included, in Wireshark's and tcpdump's format, microsecond timestamps,
Ethernet.

```sh
# 30 seconds of the network seg; varlinkctl's stdin must stay open
sleep 31 | varlinkctl call --upgrade /run/spawnah/io.spawnah.Project \
    io.spawnah.Project.CaptureNetwork '{"namespace":"lab-a","network":"seg","max_seconds":30}' > seg.pcap
tcpdump -nr seg.pcap
```

`varlinkctl --upgrade` (systemd 262's has it) writes the stream alone, with
no reply before it. With its standard input at end of file it does not
start: give it a pipe that stays open, or a terminal.

- Only a client whose policy has a `[capture]` table may capture, only its
  own namespaces' networks, and only while the network is up.
- It ends at `max_seconds` or `max_bytes`, whichever comes first, or when the
  network goes down or restarts. Each limit defaults to the policy's, and
  asking for more is `CeilingExceeded`. `max_bytes` counts the pcap's headers
  too, and is at least 24, the first one's.
- It also ends when the caller closes the connection, or only the side it
  sends on: keep that open, though there is nothing to send.
- A limit never ends the stream partway through a frame. A caller that reads
  nothing for 30 seconds is cut off wherever it is, so a capture may last
  that much past `max_seconds`.
- `snaplen`, 1 to 262144 and 262144 if not given, is the most kept of each
  frame. Frames longer than that keep their length on the wire.
- Frames are dropped, not queued, while the caller reads too slowly: a
  capture never holds the network back. The service logs how many it
  dropped, and how many the kernel did, to the journal.
- The bridge is promiscuous while a capture runs, which is how it sees frames
  between guests. The kernel undoes that when the capture ends, however its
  process ends.
- `at_once` captures may run together for a client; another is
  `CeilingExceeded` with the resource `captures`. No more than 16 may run on
  the host, all clients' together; its resource is `host_captures`.
- A change to the policy does not end a capture that is already running.
- A capture holds one of the 8 connections a user may have.

## Example

```sh
varlinkctl call /run/spawnah/io.spawnah.Project io.spawnah.Project.Plan \
  '{"namespace": "lab-4f2a", "spec": {"network": {"seg": {"mode": "switch"}},
    "vm": {"r1": {"image": "quay.io/fedora/fedora-bootc:45",
      "cards": [{"network": "seg"}]}}}}'
```

`varlinkctl introspect /run/spawnah/io.spawnah.Project` prints the interface.
