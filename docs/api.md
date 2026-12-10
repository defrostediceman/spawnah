# Local API

**Planned, not built.** The interface is fixed first, so that a client can be
written against it: [`api/io.spawnah.Project.varlink`](../api/io.spawnah.Project.varlink).

The API lets a local program that is not root plan and apply whole projects,
and run the commands spawnah has, within limits set by root. It takes a
project's whole spec, as a file does. It is another way to hand spawnah a
spec, not a second way to change resources.

## Socket

- Varlink, systemd's IPC, on `/run/spawnah/io.spawnah.Project`.
- Socket-activated: the service runs while a caller is connected, and keeps
  nothing between calls.
- Callers are identified by `SO_PEERCRED`. A caller with no policy file is
  refused.

## Policy

One file per client, owned by root, gives:

| Setting | What |
|---|---|
| uid, gid | Who the client is |
| Namespace prefix | The namespaces it may use. The service derives a project name from each, and acts only on that project |
| Import directory | Where `ImportDisk` may read from |
| Ceilings | Most VMs, memory, processors, disk and networks across its namespaces |

The ceilings protect the host. A client keeps its own quotas for its own
users.

## What is refused

A spec sent through the API may not use:
- credential commands or credential files;
- binds;
- host bridges or host network cards;
- `disk_from`, or any other host path.

A VM's disk comes from an image or from `disk_import`, which must name a
digest this same client imported. The first version does not limit which
image registries a client may use.

## Revisions

There is no state file, so a revision describes what is on the host: a hash
of the spec each of the project's units records.

- A namespace with nothing in it has the revision `""`. Call `Plan` or `List`
  first; the first `Apply` passes `""`.
- `Plan` checks `expected_revision` when given, and `Apply` always, against
  the host's revision now, under the project's lock. A mismatch is
  `RevisionConflict`, with the current revision.
- `Apply` returns the revision afterwards, also when some resources failed.
  Then `complete` is false and `errors` names them. Retry with the returned
  revision.
- If the reply was lost, `List` returns the revision and `complete`.
- A caller that disconnects, or sends nothing, never means "delete".
- `Apply`, `Reset` or `Destroy` that would lose data without
  `allow_data_loss` is `DataLossRefused`, naming the resources.
- `List` is not paged: the policy's ceilings bound its size.

## Imports

`ImportDisk(name)` copies a file from beneath the client's import directory
into the disk store, and returns its digest, size and format for
`disk_import`. Importing a stored digest again gives the same answer.

- `name` is opened beneath the import directory: an absolute path or `..` is
  refused.
- The service opens the file with the caller's own uid and groups, so the
  kernel checks that the caller may read it. (`spawnah import` on the command
  line runs as root.)
- A symbolic link anywhere in the path, a file with more than one hard link,
  or anything but a regular file is refused.
- Only raw and qcow2. The format is recorded at import. A raw file that starts
  with another format's header is refused, as is a qcow2 with a backing file,
  an external data file, encryption or features spawnah does not know.
- With `expected_digest` or `expected_size`, a file that does not match is
  refused.

## Example

```sh
varlinkctl call /run/spawnah/io.spawnah.Project io.spawnah.Project.Plan \
  '{"namespace": "lab-4f2a", "spec": {"network": {"seg": {"mode": "switch"}},
    "vm": {"r1": {"disk_import": "sha256:…", "firmware": "bios",
      "cards": [{"network": "seg"}]}}}}'
```

`varlinkctl introspect /run/spawnah/io.spawnah.Project` prints the interface.
