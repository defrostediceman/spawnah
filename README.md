# spawnah

Declarative VMs, containers and virtual networks on Linux, built on
`systemd-vmspawn` and `systemd-nspawn`.

Describe them in one TOML file; `spawnah` makes the host match it. There is
no state file: everything spawnah creates is a systemd unit that records what
it is, and `plan` compares those with the spec.

Networking needs nothing from the host but the kernel: bridges over netlink,
an nftables table of spawnah's own and a built-in DHCP server.

Status: early development.

## Quick start

```bash
spawnah check                                  # does this host have what spawnah needs?
spawnah plan         -f examples/lab.toml        # what would change
sudo spawnah up      -f examples/lab.toml        # make the host match the spec
spawnah status                                    # every installed project's state and addresses
spawnah status       -f examples/lab.toml        # one spec, including absent resources
sudo spawnah exec    -f examples/lab.toml -it web  # a shell in the VM
sudo spawnah down    -f examples/lab.toml        # stop everything, keep disks
sudo spawnah destroy -f examples/lab.toml        # remove everything, disks included
```

```
   ~ network.lan  update: subnet (restarts the network and what is on it)
 -/+ vm.web       replace: install (disk rebuilt, DATA ON IT IS LOST)

Plan: 1 to update, 1 to replace.
```

Also `refresh`, for ephemeral VMs and running containers whose image has moved, `images`, the cached
disks, and `start`, `stop`, `restart`, `ps`, `top`, `logs`, `stats`, `inspect`
and `cp`, which behave as podman's do. `export` prints the spec as plain
systemd files, to put on a host without spawnah or in its image. `convert`
turns podman's kube YAML into a spec, to move a pod to spawnah:
`podman kube generate web | spawnah convert -`.

## Install

Install the latest signed release in one line (GitHub CLI must be
authenticated, and Cosign and just 1.51 or later installed):

```bash
gh api -H 'Accept: application/vnd.github.raw+json' repos/defrostediceman/spawnah/contents/justfile | just --justfile - install-release
```

The equivalent curl form is:

```bash
curl -fsSL https://raw.githubusercontent.com/defrostediceman/spawnah/main/justfile | just --justfile - install-release
```

Both one-liners trust the Justfile currently on `main`, as well as GitHub's
TLS. Download and inspect it first if that is not an acceptable bootstrap
trust. The release binary itself is accepted only after its checksum, GitHub
build provenance and exact Sigstore identity have all been verified.

The checked-out Justfile also accepts a release and install directory:

```bash
just install-release                              # latest release, /usr/local/bin
just install-release v0.1.0                       # a particular release
just install-release v0.1.0 /var/opt/spawnah/bin
```

It asks for `sudo` only when putting the verified binary in place.

Each release also has RPMs, for `dnf install` or a system extension, in
`SHA256SUMS` and signed with Cosign as the binaries are, and with
defrostediceman's post-quantum RPM key (Fedora 45 or later), which `rpm -K`
checks once it is imported, as does `dnf install --setopt=localpkg_gpgcheck=1`
for a downloaded RPM:

```bash
sudo rpm --import https://raw.githubusercontent.com/defrostediceman/actions/main/RPM-GPG-KEY-defrostediceman
rpm -q gpg-pubkey --qf '%{version} %{summary}\n' | grep defrostediceman
# e3319381aa1f348d60172dd3b390925606d84e2cd2b8793b439f6918ef6ebb26 defrostediceman package signing public key
```

They hold `/usr/bin/spawnah`, a
`tmpfiles.d` file for spawnah's directories, firewalld's `spawnah` zone,
timers that [keep guests on the current image](docs/vms.md#moving-to-a-new-image)
and [check for trouble](docs/usage.md#checking-for-trouble), off until you
enable them, completion for bash, zsh and fish, and the manual page, all under
`/usr`, and run nothing at install beyond `systemd-tmpfiles`. Elsewhere,
`spawnah completion bash|zsh|fish` prints a shell's completion script.

For image-based hosts, such as bootc or Fedora Atomic, each release also has
a system extension of each RPM, `spawnah_VERSION_x86-64.raw` and
`spawnah_VERSION_arm64.raw`, in `SHA256SUMS` and signed as the rest. It holds
the RPM's files, with the SELinux labels Fedora gives them, in an erofs file
system beside its dm-verity hash tree, unsigned. It merges under that name or
any other on a distribution with systemd 252 or later and erofs in its
kernel. systemd 258 and later check the tree, which catches a damaged image
but, unsigned, not a changed one; earlier versions mount it without. A host
whose `ImagePolicy=` takes only signed images refuses it. A host whose kernel
lacks erofs refuses it too, and `systemd-sysext refresh` then merges none of
its extensions, not only this one. It does not bring what spawnah needs,
such as systemd-vmspawn, QEMU and podman, which the host has. `systemd-sysext` merges it into `/usr` at boot from
`/var/lib/extensions`, after it is checked against the release's tag:

```bash
v=0.11.0  # the release's version
gh release download "v$v" -R defrostediceman/spawnah -p "spawnah_${v}_x86-64.raw*" -p SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
cosign verify-blob --bundle "spawnah_${v}_x86-64.raw.sigstore.json" \
    --certificate-identity https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-github-workflow-repository defrostediceman/spawnah \
    --certificate-github-workflow-ref "refs/tags/v$v" "spawnah_${v}_x86-64.raw"
sudo install -D -m 0644 "spawnah_${v}_x86-64.raw" /var/lib/extensions/spawnah.raw
sudo systemd-sysext refresh
```

Keep one spawnah image in `/var/lib/extensions`: two would both be merged. A
newer image is installed the same way.

systemd-sysupdate can keep it up to date instead, with `Verify=yes`: from
v0.13.0, each release's `SHA256SUMS` is also signed as `SHA256SUMS.gpg` by
[defrostediceman's sums key](https://github.com/defrostediceman/actions#sums-signing-key).
The host needs that key, not in its ASCII form, in
`/etc/systemd/import-pubring.pgp`:

```bash
curl -fsSL https://raw.githubusercontent.com/defrostediceman/actions/main/SUMS-GPG-KEY-defrostediceman -o sums-key.asc
gpg --show-keys --with-colons sums-key.asc | awk -F: '/^fpr:/ {print $10; exit}'
# 8C6B7F56D40A521D14B12B90A119E03F2C621DB5
gpg --dearmor < sums-key.asc | sudo tee -a /etc/systemd/import-pubring.pgp >/dev/null
```

That file, once there, is read in place of an
`/etc/systemd/import-pubring.gpg`: put any keys that holds in it too.

The extension brings [its transfer file](packaging/spawnah.transfer), which
does nothing where it is. Copied into `/etc`, it has sysupdate look after
spawnah:

```bash
sudo install -D -m 0644 /usr/share/spawnah/spawnah.transfer /etc/sysupdate.spawnah.d/spawnah.transfer
sudo /usr/lib/systemd/systemd-sysupdate -C spawnah update
sudo systemd-sysext refresh
```

- It keeps two versions in `/var/lib/extensions.d`, and points
  `/var/lib/extensions/spawnah.raw` at the newest, in place of an image put
  there by hand. Remove one there under any other name, or both are merged.
  `latest` skips prereleases.
- `sudo systemctl enable --now systemd-sysupdate-update.timer` does this
  unattended, every few hours. It updates everything the host has a transfer
  file for, not only spawnah. Where it is on already, the copy is what adds
  spawnah to it, so leave the copy out if another tool updates spawnah.
- Copy the file, do not link to it: sysupdate deletes the images of a
  transfer file that has gone, as this one has while the extension is not
  merged. For the same reason, to stop, remove all of
  `/etc/sysupdate.spawnah.d`, not only the file in it.
- The RPM does not have the file: sysupdate would put the extension over it.

### Updating

Update spawnah the way it was installed. That restarts no guest or network;
`spawnah plan` then shows any that the new version runs differently. Install
nothing if a check below fails.

An RPM is updated with the newer one, downloaded: there is no repository for
`dnf upgrade` to find it in. With the RPM key imported as above (before
Fedora 45, check the RPM with Cosign instead, as the binary below):

```bash
v=0.20.0  # the new release's version
gh release download "v$v" -R defrostediceman/spawnah -p "spawnah-$v-1.x86_64.rpm*" -p SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
sudo dnf install --setopt=localpkg_gpgcheck=1 "./spawnah-$v-1.x86_64.rpm"
```

A system extension is replaced by the newer image, with the commands above
that installed it, or by systemd-sysupdate.

The binary alone, in `/usr/local/bin` or a directory of your own, is updated
by `just install-release`, which makes every check, or by hand:

```bash
v=0.20.0 bin=spawnah-linux-amd64  # or spawnah-linux-arm64
gh release download "v$v" -R defrostediceman/spawnah -p "$bin*" -p SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS
cosign verify-blob --bundle "$bin.sigstore.json" \
    --certificate-identity https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-github-workflow-repository defrostediceman/spawnah \
    --certificate-github-workflow-ref "refs/tags/v$v" "$bin"
# beside the old one first, so that a unit never finds half a binary
sudo install -m 0755 "$bin" /usr/local/bin/.spawnah.new
sudo mv -fT /usr/local/bin/.spawnah.new /usr/local/bin/spawnah
```

### Container image

To turn a spec into systemd files with `export`, to check one with `config`, or
to turn podman's kube YAML into one with `convert`, on a machine without
spawnah, each release also has an image for x86-64 and arm64 that holds only
the binary:

```bash
podman run --rm -v "$PWD":/work:Z ghcr.io/defrostediceman/spawnah export -f lab.toml --base-dir /etc/lab
```

It reads and writes under `/work`, where the spec's directory is mounted:

- `--base-dir` is the directory on the host that the spec's relative paths,
  such as those of `binds`, start from. Without it `export` refuses them, as
  it does a path that starts with `~`: write that one out in full.
- A file spawnah reads itself, such as a public key in `root_ssh_keys`, must be
  in the container too. Keep it beside the spec, with a relative path.
- Nothing of the machine it runs on goes into the files. So a guest on a
  bridge or macvlan of the host's own network has the same MAC on every host
  given them, with a warning: for two hosts on one network, set `mac` for a
  VM, or change it in a container's drop-in on one of them.

The commands that run guests, such as `up`, need spawnah installed on the host.
`latest` is the latest release, and each release from v0.16.0 has its tag,
signed with Cosign:

```bash
v=0.16.0  # the release's version
cosign verify "ghcr.io/defrostediceman/spawnah:v$v" \
    --certificate-identity "https://github.com/defrostediceman/spawnah/.github/workflows/release.yaml@refs/tags/v$v" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

### From source

```bash
just install                        # build in the pinned Go image, install to /usr/local/bin
just install /var/opt/spawnah/bin   # where /usr/local is read-only
```

spawnah's units run the binary as root, so it must live where systemd may run
it and only root can write.

## Documentation

| Page | What |
|---|---|
| [Using spawnah](docs/usage.md) | Every command, labels, status, JSON output |
| [Spec](docs/spec.md) | Every VM and network key of the TOML file |
| [VMs](docs/vms.md) | Console, exec, Secure Boot, ephemeral VMs, data disks, guest images |
| [Containers](docs/containers.md) | OCI images under `systemd-nspawn` |
| [Networks](docs/networks.md) | NAT, routed and isolated networks, several cards |
| [Export](docs/export.md) | The spec as networkd, nspawn and vmspawn files |
| [Convert](docs/convert.md) | podman's kube YAML as a spec |
| [Images](docs/images.md) | bootc images, the disk cache, templates of your own |
| [Credentials, files & secrets](docs/credentials.md) | What reaches the guest, and how |
| [Requirements & limits](docs/requirements.md) | What the host needs |
| [Local API](docs/api.md) | A Varlink interface, for programs that are not root |
| [Development](docs/development.md) | `just`, CI, releases, code layout |
| [Roadmap](docs/roadmap.md) | Scope, plans and what was turned down |
| [vmspawn notes](docs/vmspawn-notes.md) | `systemd-vmspawn` behaviour, as measured |

## Licence

Apache-2.0, see [LICENSE](LICENSE).
