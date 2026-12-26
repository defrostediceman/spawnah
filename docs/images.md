# Images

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
 -/+ vm.web  replace: image (quay.io/example/os:1 has moved, sha256:0f3c5a7be912 to sha256:9d41e6c0b85f) (disk rebuilt, DATA ON IT IS LOST)
```

- So a tag that is rebuilt upstream rebuilds the VM at the next `up`, which
  asks first, as for any replace; `up -y` does not ask. A name with a digest
  in it never moves and is the way to hold a VM still.
- Pinning a VM to the image it has keeps its disk: when `image` becomes a
  name with the digest its disk was built from, the plan is an update, which
  restarts the VM. `spawnah inspect web` shows that digest as `image_digest`.
  The digest of a multi-platform index is taken too, if the registry can be
  asked which image it stands for on this host; if it cannot, the plan says
  so and is a replace. Any other change of `image` is a replace. The guest
  goes on following the name it was installed with (below).
- An image that cannot be looked up gets a `note:` line and is planned as if
  it had not moved: with no network, or a name that gives no registry. A
  plan with nothing else in it then says that it could not check, and does
  not say the host matches the spec.
- A name under `localhost/`, where podman keeps images built on the host, is
  asked of root's podman, not a registry: building it again moves it as a
  new push moves a tag. See [templates](#templates-images-of-your-own). Only root's podman has these,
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

## Templates: images of your own

A bootc image is a container image, so a VM template is a `Containerfile`
on top of one: what every VM of a kind should have, built once on the host
and named under `localhost/`.

```containerfile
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

The disk built from an image is kept, so the next VM with the same `image`,
size and install options is a copy and not a build. Another name for the same
image, such as a second tag or its digest, gets a disk of its own, since the
guest's own `bootc upgrade` follows the name its disk was installed with. The
disk is built from the image podman had for the name when it was looked up, by
its ID, so a name that moves during the build does not change what the disk
holds; the guest still follows the name. `destroy` leaves these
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
