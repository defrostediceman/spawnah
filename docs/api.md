# Local API

The interface is
[`api/io.spawnah.Project.varlink`](../api/io.spawnah.Project.varlink).
`GetInfo`'s `capabilities` say what a host serves; any change to the
interface comes with a new `api_version`.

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
```

- The files and the directory must be root's, and writable by nobody else.
- `images` lists the repositories, each ending in `/`, that the client's VMs
  may boot. spawnah installs an image's disk by running the image as root
  with the host's devices, so list only images trusted as root is: a client
  that can push to one of them can run anything on the host.
- Each namespace gets a project of its own, named by `project_prefix` and a
  number. `project_prefix` is 1 to 4 letters and may not overlap another
  client's.
- The ceilings protect the host. A client keeps its own quotas for its own
  users.
- `disk` counts a VM's disk and data disk as large as their files are, where
  that is more than its spec says: an `Apply` that failed may have grown one,
  and a data disk taken out of the spec is there for as long as the VM.
- A VM whose replace fails gets its old disk, memory and processors back, and
  one whose update fails its old memory and processors, while the rest of the
  `Apply` goes on. So while another VM is made, or takes more memory,
  processors or disk, each VM there is counts as the larger of what it has of
  that now and what the spec asks for. To give one VM's room to another within
  a ceiling takes two `Apply`s: the change to the first, then the other. The
  `hint` of `CeilingExceeded` says when that is why. A change that only gives
  room up counts as the spec says.
- A policy narrowed holds what is made from then on. What a namespace has
  already is still listed, started and stopped; `Plan`, `Apply` and `Reset`
  hold its VMs to the policy as it is.

## What is refused

A spec sent through the API has only networks and VMs, and only keys that
name no host path and run no command of the client's on the host. What a
machine says it is, is the host's to say too. Refused:
- containers, `project` and `auth_file`;
- credentials, credential commands, secrets and files;
- host bridges, `bridge` or a card's;
- `ports`, which would take connections made to the host;
- `disk_from`, `uki` and `secure_boot_vars`;
- `smbios`;
- an SSH key given as a file, not written out;
- an image that is not a registry's, named in full, such as
  `oci-archive:` or `localhost/`, or not in the policy's `images`;
- `null` for any key: leave it out instead;
- a network whose bridge name, a short hash of the project's and the
  network's names, is another project's network's: give it another name.

A network's `block` is allowed: it only takes away from what the client's own
guests can reach. It is the client's to leave out, so it does not protect the
host's networks from a client.

A VM whose image's tag has moved is [left to upgrade
itself](images.md#when-an-image-moves), and `Plan` has no action for it. With
`"upgrade": "rebuild"` it is a `replace`, which loses data; `Reset` rebuilds
one either way.

A VM's disk comes from an image in the policy's `images`, or from
`disk_import`, which must name a digest this same client imported.

## Revisions

A revision describes what is on the host: a hash of what each of the
project's units records of its spec, its disk and its image. Beside the
project, the service keeps the namespace it is for, the spec last applied,
and the spec each resource was last made from, for `List` and `Get`. A
resource that is there but was never made in full, as one whose first start
failed, has the spec `{}`.

- A namespace with nothing in it has the revision `""`. Call `Plan` or `List`
  first; the first `Apply` passes `""`.
- `Plan` checks `expected_revision` when given, and `Apply` always, against
  the host's revision now; `Apply` under a lock, so a client's changes are
  made one at a time, a second waiting for the first. A mismatch is
  `RevisionConflict`, with the current revision.
- `Apply` returns the revision afterwards, also when some resources failed.
  Then `complete` is false and `errors` names them. Retry with the returned
  revision.
- What can be found wrong before anything is changed, such as a data disk
  larger than the spec's, stops `Apply` before it starts, with an entry in
  `errors` for each. `Plan` does not report these.
- If the reply was lost, `List` returns the revision and `complete`, which
  is false while the host differs from the spec last applied.
- A caller that disconnects, or sends nothing, never means "delete".
- `Apply` of a spec with nothing in it, to a namespace with something in it,
  is `InvalidSpec`: `Destroy` is for that, and forgets the namespace.
- `Apply`, `Reset` or `Destroy` that would lose data without
  `allow_data_loss` is `DataLossRefused`, naming the resources.
  `Destroy` names a data disk left by a VM that is gone as that VM,
  `vm.NAME`, though `List` has no such resource.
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
- A `Watch` or console lasts as long as the caller keeps it, within the 8
  connections a user may hold and the 64 all users share.

## Example

```sh
varlinkctl call /run/spawnah/io.spawnah.Project io.spawnah.Project.Plan \
  '{"namespace": "lab-4f2a", "spec": {"network": {"seg": {"mode": "switch"}},
    "vm": {"r1": {"image": "quay.io/fedora/fedora-bootc:45",
      "cards": [{"network": "seg"}]}}}}'
```

`varlinkctl introspect /run/spawnah/io.spawnah.Project` prints the interface.
