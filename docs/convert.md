# Convert

`spawnah convert` turns podman's kube YAML into a spec, to move a pod from
podman to spawnah. It prints the spec, and on standard error a warning for
each thing that is not converted or behaves otherwise. Read them all.

```bash
podman kube generate web | spawnah convert - > web.toml   # a pod podman runs
spawnah convert web.yaml > web.toml                       # a file for podman kube play
spawnah convert --project lab web.yaml > lab.toml         # another project's name
spawnah plan -f web.toml
```

It reads only the file it is given: nothing of podman's, the host's or the
network's. So it runs as any user, and in the [container image](../README.md#container-image):

```bash
podman run --rm -v "$PWD":/work:Z ghcr.io/defrostediceman/spawnah convert web.yaml > web.toml
```

It exits 0 with warnings, and 1 only for input it cannot read or that holds
no pod. It prints its warnings then too, so they say what it found.

## What it reads

- A `Pod`, and the pod of a `Deployment`, `DaemonSet` or `Job`, as
  `podman kube play` takes them, in one file or several documents of one.
- A `ConfigMap`, for the environment of a container that names it.
- A `Secret`, only to name its keys: what a Secret holds is never written
  into the spec. But see below for what `podman kube generate` writes.
- A `PersistentVolumeClaim`, to say its size.

Each of a `List`'s items, or a `PodList`'s, is read as a document of its own
would be. Anything else, such as a `Service`, is warned of and left out.

## What becomes what

| Kubernetes | Spec |
|---|---|
| A container of the pod the project is named after | `[container.CONTAINER]`, so its machine and unit are `PROJECT-CONTAINER`. `podman kube generate` writes a container `podman kube play` made as `POD-CONTAINER`: the `POD-` is taken off |
| A container of another pod, or any with `--project` | `[container.POD-CONTAINER]`, as podman kube play names it, never with `POD-` twice |
| A name spawnah does not take | Made into one. A long one is shortened and ends in a hash, and one that another has ends in another hash, the same each time |
| The pod's name | `project`, with only a-z and 0-9, unless `--project` names one |
| `image` | `image`. A short name, such as `nginx`, is warned of: write it in full |
| `command` | `entrypoint`. Both drop the image's command |
| `args` | `command` |
| `env`, a ConfigMap's value in `valueFrom`, `envFrom` | `env`. `env` wins over `envFrom`, as in Kubernetes |
| `workingDir` | `workdir` |
| `securityContext.runAsUser`, the pod's or the container's | `user`. `runAsGroup` is warned of: the user's group is the one the image gives it |
| `securityContext.capabilities.add` | `capabilities` |
| `resources.limits.memory`, `cpu` | `memory` and `cpus`, at least 16M and 0.01. Requests are ignored |
| `restartPolicy` | `restart` |
| The pod's labels | `labels`, each that spawnah takes |
| A `hostPath` | A bind of that path |
| A podman volume, a `persistentVolumeClaim` | A bind of `/var/lib/spawnah-volumes/PROJECT/CLAIM` |
| An `emptyDir` two containers share | A bind of `/var/lib/spawnah-volumes/PROJECT/POD-VOLUME` for both. Where that is a claim's directory too, the second ends in a hash, with a warning |
| An `emptyDir` one container has | Nothing: it writes into its own layer |

`$(NAME)` in `command` or `args` is replaced with the value of the
container's env variable `NAME`, as written, and `$$` with `$`, as podman
kube play does. A variable convert does not know, such as a Secret's, is
left as it is written, with a warning. An `env` value is left as it is,
as podman leaves it, with a warning where it has a `$(NAME)`: Kubernetes
would put the value of the variable before it there. The output of `podman
kube generate` is expanded already, so nothing in it is expanded again.

The YAML's literal values go into the spec as they are. `podman kube
generate` writes every value a container has as one, those of its secrets
included: a password set with `-e`, or a podman secret given as an env
variable, is in the spec too, in plain text. For its output a warning says so once, and another
names each variable whose name looks like a secret's: with `PASS`, `SECRET`,
`TOKEN`, `_KEY`, `AUTH`, `CREDENTIAL`, `DSN` or `CONN` in it. Move them to
[credentials](credentials.md), or keep the spec where only root can read it.

## For export

`up` reads an image's entrypoint, command, environment, directory and user
as it unpacks it, so a container with `args` and no `command` runs after the
image's entrypoint, with the image's environment. [`export`](export.md)
does not read the image, and its files run only what the spec says. A
converted container with `args` alone, such as podman's of postgres, would
then start without its entrypoint and its environment, and stop at once.
Each one is warned of. Before an export, add to it the entrypoint, and the
env its program needs, from the image. Put the env in the
`[container.NAME.env]` table convert wrote, which a second `env` would
clash with:

```bash
podman image inspect --format '{{json .Config.Entrypoint}} {{json .Config.Env}}' docker.io/library/postgres:17-alpine
```

```toml
[container.db]
image      = "docker.io/library/postgres:17-alpine"
entrypoint = ["docker-entrypoint.sh"]      # added
command    = ["postgres"]

[container.db.env]
POSTGRES_DB = "app"
PGDATA      = "/var/lib/postgresql/data"   # added
PATH        = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"   # added
```

## Networks

The containers of a pod share `localhost`. So they are given no `networks`:
each then shares the host's network, and they still reach each other on
`localhost`. A `hostNetwork` pod is the same. That means:

- Every port they listen on is reachable from the host, and from what can
  reach the host.
- A container cannot listen on a port below 1024 there. Each such port is
  warned of: have the program use another, or give the container a network
  of the spec's, and reach the others by address.
- spawnah publishes no ports. A `hostPort` other than the `containerPort` is
  warned of: the container is reached on its own port.
- Two containers on one port cannot both listen. That is warned of too.

## Volumes

A podman volume, or a claim, becomes a directory under
`/var/lib/spawnah-volumes/PROJECT`, one for each. `destroy` never removes it.
spawnah neither makes it nor copies anything into it:

- Make the directory, and give it to the user the container runs as.
  A file of user N on the host is user N's in the container.
- Copy the volume's data, its owners kept, before the first start. podman
  keeps it in `/var/lib/containers/storage/volumes/NAME/_data` as root, and
  under `~/.local/share/containers/storage/volumes/` as a user. `podman
  volume inspect NAME` says where. A rootless podman's files have other
  numbers on the host: give them those of the users in the container.
- The directory has no size, whatever the claim asked for.

A bind's paths, and `workingDir`, must be full paths of ASCII, with no
space, control character or any of `" ' \ % $ : ,`, as spawnah takes them.
One that has any of these is warned of and left out.

A shared `emptyDir` keeps what is in it when the containers stop, which an
`emptyDir` does not, and is on the host's disk, even one that was in memory
with `medium: Memory`: mount a tmpfs there on the host to keep it in memory. A `subPath` is joined to the bind's host path, which
must then be there. A ConfigMap's or a Secret's files are not converted: put
them in files on the host and bind them, or give a secret to the container
as a credential.

## What is not converted

Each of these is warned of, by the container and the field:

- Secrets, in `env`, `envFrom` or a volume. Give the container a
  [credential](credentials.md), or set the value by hand.
- Init containers, probes and lifecycle hooks.
- `privileged`, `capabilities.drop`, `hostPID`, `hostIPC` and the rest of
  `securityContext` but the user and the capabilities added.
- Devices, a `hostPath` of type `CharDevice` or `BlockDevice` included.
- `imagePullPolicy`: spawnah pulls an image it lacks, and looks a tag up
  again at each `plan`, `up` and `refresh`.
- Annotations, but podman's record of the pod a container was made in, and
  `bind-mount-options`. That one says what podman did to a bind's host path:
  a warning says that spawnah relabels nothing for SELinux, for `:z` and
  `:Z`, and chowns nothing, for `:U`, so the path must have a fitting label
  and owner already. `podman kube generate` records it for one bind only.
- `replicas` above 1: one of each container is converted.
- Any other field, and any field convert does not know, set to anything,
  `false` included: `allowPrivilegeEscalation: false` is warned of, as
  nspawn does not keep a container's programs from gaining privileges.
  Only an empty one, such as `resources: {}`, and a `false` that a spawnah
  container meets anyway, such as `tty`, `hostPID`, `hostUsers`,
  `readOnlyRootFilesystem`, `runAsNonRoot` or `setHostnameAsFQDN`, and
  `procMount: Default`, are left out with no warning.
