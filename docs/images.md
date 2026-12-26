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

## When an image moves

`plan` and `up` ask the registry what each image's name stands for now, and
compare it with what the VM's disk was built from. What a tag that has moved
does depends on the VM:

| VM | A moved tag |
|---|---|
| Keeps its disk (the default) | A note in the plan, and no change: [the guest upgrades itself](#how-a-guest-upgrades-itself) |
| Keeps its disk, with `upgrade = "rebuild"` | A replace: a new disk, and what is on the old one is lost |
| `ephemeral = true` | A refresh: a new disk from its next start. See [moving to a new image](vms.md#moving-to-a-new-image) |

```
note: vm.web: quay.io/example/os:1 has moved, sha256:0f3c5a7be912 to sha256:9d41e6c0b85f; the guest upgrades itself, or spawnah up --replace web rebuilds its disk
No changes. The host matches the spec.
```

- The note alone leaves the plan clean: `plan` exits 0 and `up` does nothing.
  Any other change to the VM goes through as it would have, on the disk it
  has. `plan --json` lists the note under `moved_images`.
- spawnah does not ask the guest what it runs. The note compares the tag with
  the disk's first image, so it stays once the guest has upgraded itself,
  until the disk is rebuilt. `bootc status` in the guest says what it runs.
- With `upgrade = "rebuild"`, a tag that is rebuilt upstream rebuilds the VM
  at the next `up`, which asks first, as for any replace; `up -y` does not
  ask:

  ```
   -/+ vm.web  replace: image (quay.io/example/os:1 has moved, sha256:0f3c5a7be912 to sha256:9d41e6c0b85f), upgrade = "rebuild" (why the move replaces the disk, though the guest may already run the new image) (disk rebuilt, DATA ON IT IS LOST)
  ```

- **Setting `upgrade = "rebuild"` on a VM whose tag has moved already has the
  next `up` replace its disk**, even if the guest has upgraded itself since
  and runs the new image: it cannot be set for later moves alone. The note
  says which VMs those are. On any other VM the key changes nothing until the
  tag moves, and taking it out restarts nothing.
- **Another name in `image` is a replace, whatever `upgrade` says**:
  `os:2` for `os:1`, or another repository, is a new disk. To take the VM
  there without losing its disk, run `bootc switch` in the guest and leave
  `image` as it is.
- A name with a digest in it never moves. Pinning a VM to the image it has
  keeps its disk: when `image` becomes a name with the digest its disk was
  built from, the plan is an update, which restarts the VM. `spawnah inspect
  web` shows that digest as `image_digest`. The digest of a multi-platform
  index is taken too, if the registry can be asked which image it stands for
  on this host; if it cannot, the plan says so and is a replace. A VM made
  from a name with a digest has no `image_digest`: its name says it, and
  another name with the same digest, with a tag added or on a mirror, is an
  update too.
  It is the disk's first image that counts: pinning to a newer one that the
  guest has since upgraded itself to is a replace too, and loses the disk.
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
  rebuilt; with `upgrade = "rebuild"`, `plan` and `up` say so in a note
  whenever the registry answers. An ephemeral VM is not left so: it is
  refreshed, since a new disk costs it nothing.
- Only a registry reached over HTTPS with a certificate the host trusts is
  asked, with the login `auth_file` holds for it as a user and password.
  podman's own registry settings, mirrors and credential helpers included,
  are not read.

### How a guest upgrades itself

The guest is a bootc system that follows the name in `image` as it was when
the disk was built. `bootc upgrade` in the guest fetches what that name stands
for now and puts it beside the root that runs; the next boot of the guest is
into it. `/etc` and `/var` are kept, and `bootc rollback` goes back.

```sh
bootc upgrade --check     # is there anything newer?
bootc upgrade --apply     # fetch it, and reboot into it if there is
bootc status              # what runs, and what is waiting
```

- An image can do this by itself. A stock fedora-bootc 45 does: its
  `bootc-fetch-apply-updates.timer` runs `bootc upgrade --apply` within three
  hours of a boot and about every eight hours after, and **reboots the guest**
  when there was something new. `systemctl mask --now
  bootc-fetch-apply-updates.timer` in the guest, or in the image, stops that.
  The timer does nothing on a disk with `install.composefs`: its service runs
  on ostree alone. `bootc upgrade --apply` works there, by hand or from a
  timer of your own.
- The reboot is inside the VM: the host's unit does not restart, and spawnah
  has no part in it.
- On an image with ostree, systemd 262's own automount of the EFI partition on
  `/boot` may take ostree's mount from there at shutdown before the upgrade is
  written, and the guest then boots what it ran before. Its journal has
  `Remounting /boot read-write: Invalid argument`. A stock fedora-bootc 45 did
  that once in two upgrades; nothing is lost, and the timer tries again.
  `systemctl mask boot.automount` in the image or the guest prevents it, as
  does `install.kernel_args = ["systemd.gpt_auto=0"]` for a new disk.
- The guest needs a way out to the registry: not on an `isolated` network or
  a `switch` with none, nor to a registry its network's
  [`block`](networks.md#what-guests-may-reach) keeps it from.
- `auth_file` is the host's. For a private image the guest needs a login of
  its own, in `/etc/ostree/auth.json`; [`inject.files`](credentials.md#files)
  can put one there.
- An upgrade changes the image and not how it was installed: the keys under
  `[vm.NAME.install]` are the disk's.
- A VM made by spawnah v0.19.22 or older may follow another name for the same
  image, that of a VM made before it, whose disk it was copied from. `bootc
  status` says which name it follows, and `bootc switch` changes it.
- Pinning `image` in the spec does not pin a guest that is there already: it
  goes on following the tag it was installed with. `bootc switch
  quay.io/example/os@sha256:...` in the guest pins it. A VM made from a
  name with a digest finds nothing to upgrade to.
- A guest cannot upgrade itself from a `localhost/` image. That name means
  the host's own podman, which the guest cannot reach: its `bootc upgrade`
  looks for a registry on the guest itself and fails, the timer's too. Rebuild
  such a VM with `up --replace`, or have `up` do it with
  `upgrade = "rebuild"`; or push the image to a registry the guest can reach,
  name that in the spec, and it upgrades as any other.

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
- Building it again under the same name is a new image. An ephemeral VM gets
  it at its next start after `refresh`, and a container is restarted onto it.
  A VM that keeps its disk stays as it is, with a note in the plan, and
  cannot fetch it itself (above): `up --replace web` rebuilds its disk from
  it, as each `up` does for a VM with `upgrade = "rebuild"`.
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
