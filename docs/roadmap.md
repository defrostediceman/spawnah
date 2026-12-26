# Scope and roadmap

What spawnah is for, what feedback it has taken on, and what it has turned down.

## Scope

spawnah makes one host's VMs and virtual networks match a TOML file. These choices are fixed, and requests are judged against them:

- spawnah is systemd-native. VMs run under `systemd-vmspawn`. Containers run under `systemd-nspawn`, in the same model.
- spawnah creates its own networks: a bridge over netlink, an nftables table of its own and its own DHCP server. A VM may also join a bridge the host owns: spawnah attaches to it and never changes or removes it.
- The spec is the only description of what should exist. `start`, `stop` and `restart` run or stop resources the spec already names. They do not add, remove or reconfigure them, and nor do `exec`, `ps`, `logs`, `stats`, `inspect` or `cp`.
- No state file. What exists is read back from the units spawnah wrote.
- Nothing is needed from the host beyond `systemd-vmspawn` and what it runs, KVM and podman.

A request that fits is added. A request that needs one of these bent is deferred or declined, and the reason is recorded here.

## Feedback taken

From the operators of a libvirt host moving to spawnah (4 ephemeral CI runners and 1 agent VM, all bootc), and from the maintainers of the tool they used before.

### Hardening, before anything new

All built.

| Item | Why |
|---|---|
| A spec with no resources does not delete a project's resources through `up` | A mistyped file must not empty a host |
| Plan lines say why: which setting changed | A bare "update" or "replace" cannot be reviewed |
| Errors are one cause line and one `hint:` line; a backend's own output only with `-v` | Raw podman output buried the cause |
| Refusing to destroy data without an answer names the flag that allows it | Unattended runs must fail clearly |
| `status` says when a VM has no lease yet | "Is it up?" needs an answer without a guest agent |
| `spawnah check`: each host prerequisite, ok, failed or missing, without root | Problems surface before `up` |
| What a guest kernel panic does to the VM's unit is known and handled. An ephemeral VM on x86 ends and starts again with a new root | A hung guest must not stay "active" for ever |
| Docs: match guest NICs by MAC or type, not name; credentials are readable by the whole guest | Both bit the previous tool's users |

### Features for the first workload

Accepted. Not built yet unless marked. All fit the scope: they are things vmspawn, bootc or spawnah's own DHCP server already do.

| Item | How it fits |
|---|---|
| Fixed addresses: a VM's `mac` and `ip` reserved in DHCP (built) | spawnah serves DHCP, so a reservation is a pool entry. A reservation must lie inside the network's subnet and is taken out of the dynamic pool. The network reads reservations from the VMs' units, so there is still no state file |
| Credentials from files, by name (built) | vmspawn's `--load-credential`. The value is never on a command line or in plan output |
| Ephemeral root: every boot starts from the pristine image (built) | vmspawn's `--ephemeral`, with the unit restarting on a clean exit |
| One persistent data disk per VM, kept across rebuilds (built) | vmspawn's `--bind-volume`, which `--ephemeral` accepts. A delete says a data disk goes with the VM |
| Private images: an auth file for pulling (built) | podman's `--authfile` |
| bootc install options: filesystem, composefs, boot loader, kernel arguments (built) | Arguments to `bootc install` |
| A moved image tag is noticed (built) | Resolve the digest at plan time and show the rebuild as a plan line. Since, only for a VM with `upgrade = "rebuild"`: see below |
| A VM joins a bridge the host owns (built) | The VM's tap is attached to a named bridge. spawnah serves no DHCP on it, adds no firewall rules for it and never deletes it. Hosts have other tools on them, and spawnah has to coexist |
| A credential whose value comes from a host command, run before each start (built) | For single-use tokens. The command's output becomes that one credential; it is not a general hook. A command in trouble is tried again ever more slowly and never given up on |

### After the first workload ran

From the same operators, once their runners were on spawnah.

| Item | State |
|---|---|
| Listing and pruning cached base disks | Built. `spawnah images` and `spawnah images prune`. Which disks are in use is read from the VMs' units |
| Environment variables for a credential command | Built. `inject.credential_env`. A token minter needs `HOME` and the like, and a wrapper script for that alone is a trap |
| `status` shows a VM's restart count and its last credential-command failure | Built. Both are read from systemd, so there is still nothing kept beside the units |
| Longer project and VM names for a VM on a network | Built. A first card whose tap name, `vt-` and the machine's, would not fit an interface name gets a sum instead, as further cards do. Machines whose names fit keep the tap they had |
| Environments: the same VMs several times over in one spec | Built. `env.ENV.vm.NAME` and `env.ENV.network.NAME` are the project's `ENV-NAME`, find their own environment's networks first, and are labelled `env`; `-e ENV` picks one out |
| A serial number on the data disk | Later. vmspawn's `--bind-volume` gives none; a filesystem label works today |
| An ephemeral VM moves to a new image between its runs, unattended | Built. A moved tag is a refresh for an ephemeral VM: a new disk waits for its next start. `spawnah refresh` does only that, and restarts a running container whose image alone moved, for a timer |
| Removing one cached disk by name | Built. `spawnah images rm DISK...` |
| Secrets kept encrypted on the host | Built. Files encrypted with `systemd-creds` for credential commands (`inject.secrets`), for the guest (`inject.credentials`) and for pulling (`auth_file`). The runners' token then sits on the host as ciphertext |
| A credential encrypted to the guest's own TPM | Later. So that the host passes on ciphertext only that guest can read, for long-lived secrets of a VM that keeps its TPM |
| The VMs on a network kept from each other | Built. `network.NAME.isolate_guests`. The guests' own firewalls were the only thing between a runner and the agent |
| A longest time for an ephemeral VM to run from one start | Built. `vm.NAME.max_uptime`: the host stops the VM and it starts again with a new root. A runner stuck before it finished booting showed as running, and nothing inside it could tell |
| A guest that boots, fails at its work and powers off, over and over, is slowed down | Built. `vm.NAME.healthy_status`: the guest reports when it is in working order, and a start that ends without that counts as trouble. Counting starts would not do: a runner on a queue of short jobs restarts as often as a broken one |
| A unit changed by hand, or disabled, shows in the plan | Built. Each unit records a sum of what spawnah wrote, and `up` puts it back |
| A VM keeps its disk where it can | Built. A larger `disk` grows it, and an `image` pinned to the digest the disk was built from is the same disk. Both were a replace, which lost it |
| A VM that keeps its disk upgrades itself | Built. bootc's own way: a moved tag is a note in the plan, not a replace, so the plan stays clean and no other change to the VM costs its disk. `vm.NAME.upgrade = "rebuild"` has `up` rebuild it, as before |
| `plan` says what `up` would refuse | Built. One set of checks for both, which names everything wrong at once and exits 1. A plan that looked fine was refused by `up` for a missing credential file, one at a time |
| One VM's disk built again on demand | Built. `up --replace VM` plans a replace for the VM named, whatever else has or has not changed. Not a command of its own: it is the same plan and the same question as any replace |
| Secure Boot with the operator's own keys | Built. `vm.NAME.secure_boot_vars` names a file of firmware variables holding those keys, and the VM's variables start as a copy of it. The firmware itself stays the host's |
| Forwarding without masquerade | Built. `network.NAME.mode = "routed"`: guests keep their own addresses and the outside reaches them |
| A screen over VNC, for Cockpit | Built. `vm.NAME.display = "vnc"`: a graphics card, and QEMU serves its screen on a root-only unix socket beside the console, where cockpit-machined finds it. No network port, and nothing in spawnah itself to view it with |
| BIOS guests | Built. `vm.NAME.firmware = "bios"`. A fedora-bootc 45 disk boots with it, with its credentials and its TPM |
| A start order between VMs | Built. `vm.NAME.depends_on` orders the VMs' units |
| Several network cards per VM | Built. Up to 16 of the spec's networks and a host bridge. Every card is asked of QEMU through `SYSTEMD_VMSPAWN_QEMU_EXTRA`, at a PCI address of spawnah's |
| Acting on some of the VMs | Built. `vm.NAME.labels` and `-l key=value` on every command that works from the spec. Nothing outside the VMs picked out is deleted or changed |
| When a VM is started again | Built. `vm.NAME.restart`: `on-failure`, `always` or `never` |
| A VM that boots a UKI, with no disk | Built. `vm.NAME.uki` names a `.efi` that vmspawn boots directly; a root in its initrd runs from memory. `vm.NAME.console = "serial"` for one that writes to `ttyS0` |
| A VM from a disk built elsewhere | Built. `vm.NAME.disk_from` copies a raw or qcow2 file to be the VM's disk, for VMs moved from libvirt |
| Containers under `systemd-nspawn` | Built. `container.NAME` runs an OCI image as podman would, pulled and unpacked by `up`, with its program, environment, directory and user unless the spec says otherwise. Writes go to a throwaway layer, except in binds, which are mapped and not chowned. `spawnah exec` runs a shell or command in one |
| A container's environment variables from files | Built. `container.NAME.env_files`, encrypted files too. Many images take a password only as a variable, and `env` puts it in a unit every user of the host can read |
| Containers on the spec's networks | Built. A network namespace per container, made before it starts: a veth on each network's bridge, addressed from the network's DHCP server and held by its firewall as a VM's card is |
| Ports published from a container or VM on a `nat` network | Built. `ports`, as `podman run -p` has them, to a guest with a fixed address. The network reads them from the guests' units, as it does reservations, so an edit restarts nothing. Not on the host's loopback addresses |
| Guests kept from the LAN and the host, with the internet still in reach | Built. `network.NAME.block`, for `nat` and `routed` networks: networks, `private` and `host`. `isolate_guests` keeps guests from each other and `isolated` from everything; there was nothing between, for a CI runner beside a NAS |
| Containers on the host's networks | Built. One of a veth on the host's bridge, a macvlan, an ipvlan, or a NIC of the host's moved in, with a fixed address |
| A VM that is only started by hand | Built. `vm.NAME.autostart = false` |
| A VM's console kept on the host | Built. `vm.NAME.log_console` copies it to the journal under the VM's unit, so a boot that failed can be read after the VM has cycled |
| VMs that share most of their keys | Built. `vm_template.NAME`, and `template = "NAME"` on a VM, with `{name}` in its strings. Filled in when the spec is read, so nothing else sees a template; `spawnah config` prints the result |

### Looking after what is installed

Found lacking when a host has to be looked after with no spec at hand.

| Item | State |
|---|---|
| Commands that take names, without a spec | Built. `logs`, `start`, `stop`, `restart`, `inspect`, `stats`, `cp`, `ps` and `top` find an installed VM or container by the name `ps` shows, as `exec` does. `start` and `restart` read `autostart` from the unit. The commands that act on a whole project still need its spec |
| The host-wide `status` says what is wrong as the one of a spec does | Built. A VM in trouble and a credential command that failed show in both, and without root both say what they could not read |
| An answer for monitoring | Built. `status --check` prints only what is wrong and exits 2 if anything is, for a timer. It reads systemd and the VMs' notes of trouble, and keeps nothing of its own |
| A guest stopped only until the host next boots | Built. `stop --until-boot` leaves the unit enabled. Until then a file under `/run` says that it was meant, which systemd cannot, so that `refresh` leaves it stopped and `status --check` does not call it wrong. It holds when the unit was last started, so any start makes it void, and it goes with the boot |

### Moving the rest of a libvirt host

From the same operators, moving their remaining VMs (17 made by hand, copied in with `disk_from`). Accepted.

| Item | How it fits |
|---|---|
| Several host bridges on one VM | A VM's cards may each be on a network of the spec or a bridge the host owns, in a list. spawnah still only attaches to a host bridge |
| A MAC for every card, in a stable order | The guest's DHCP reservations, firewall rules and network profiles hold today's MACs. The first card's `mac` already exists; this gives every card one |
| A network that gives no default route | Built. `network.NAME.default_route = false`: DHCP sends no router or DNS servers, for a guest whose default route is on another card |
| A running VM put back on a host bridge it has come off | Built. A bridge that is made again drops its VMs, and so does one NetworkManager activates again. The process that runs the VM looks every two seconds, so nothing restarts and the unit is as it was. It only attaches: the bridge stays the host's, and a card on another bridge, or set down, is left alone. A container on a host bridge has no such process and stays cut off |
| A fixed PCI slot per card | Built. Every card, the first too, is at an address of spawnah's, so guest interface names stay the same across spawnah and systemd versions |

### A local API for a lab platform

From a platform that runs short-lived network labs for many users, each lab a set of VMs on isolated networks. Accepted. The spec stays the only description of what exists: the API takes a whole project's spec, as a file does, so this is another way to hand one over, not a second way to change resources.

| Item | How it fits |
|---|---|
| A root Varlink service, `io.spawnah.Project`, socket-activated | Built. `spawnah api enable`. systemd's own IPC. Callers are identified by `SO_PEERCRED` against a policy file per client |
| `Plan` and `Apply` of a whole project spec, with an expected revision | Built. The revision is a hash of what the project's units record, so it describes the host. Beside each project the service keeps only the namespace and the spec last applied, for `List`. After a partial `Apply` it is the host as left, returned with the errors. A caller that goes away never means "empty" |
| `List`, `Get`, `Start`, `Stop`, `Restart`, `Reset`, `Destroy` and an event stream | Built. The commands spawnah has, scoped to the caller's projects. `Reset` replaces a VM's disk, firmware variables and TPM, and needs leave to lose data |
| A console stream, then a vsock channel to the guest | The console is built, as `AttachConsole`; the vsock relay is to come |
| Disks only from the caller's import directory | Built. `ImportDisk` copies a file from there into a store kept by digest, and a VM names it with `disk_import = "sha256:…"`. A caller never names a host path. Credential commands, binds, host bridges and host NICs are refused through the API |
| A network that is only a switch | Built. `mode = "switch"`: a bridge with no host address, subnet, DHCP or guard, for routers and firewalls in the guests. Two such networks may carry the same addresses |
| Each network's bridge and each card's tap in `inspect` | Built. For a separate capture tool |
| Ceilings per caller: VMs, memory, processors, disk, networks | Built. Defence in depth for the host; the platform keeps its own quotas |

### Later

In scope, not needed yet.

| Item | Note |
|---|---|
| A guest's kernel panic acted on for a VM that keeps its disk | QEMU ends with status 0 on one, so `Restart=on-failure` would leave the VM off. It needs something that reads QEMU's events |
| DHCP classless static routes | A network with a way out already gives a VM a default route through the host, so there is nothing yet for such a route to add |
| A limit on how much an ephemeral VM may write | Its throwaway layer grows with the guest's writes, up to the disk's size |
| Ephemeral VMs sharing one disk instead of a copy each | vmspawn allows it; needs base-disk pruning to know about them first |
| Container GPUs and seccomp changes | After containers on networks |
| DHCP on a container's interface on a network of the host's | Needs something to renew the lease for as long as the container runs |
| An image's `VOLUME`s made for it | Each needs a bind for now |
| Networks rendered as systemd-networkd files | An alternative to the built-in netlink path, for hosts that already run networkd. Netlink stays the default |
| Units generated at boot from a spec shipped in the host image | For image-based hosts. A generator cannot build disks, so that work would move into the units |

### Declined

| Item | Reason |
|---|---|
| Snapshots, export to other formats | Snapshots are not part of making a host match a spec. Export is built, as systemd files: `spawnah export` writes networkd files, `.nspawn` files and vmspawn services, so the same guests run on a host without spawnah. See [Export](export.md) |
| A libvirt backend | Not planned. spawnah replaces libvirt on a host; it does not drive it. To be looked at again if a UI becomes a requirement |
| A second way to create, change or destroy a resource, beside the spec | `start`, `stop` and `restart` only run or stop what the spec already describes. What exists is still the spec's to say, so two descriptions of the host cannot drift apart |
| A rootless mode | Disks can be built without root (bcvk does it in a VM), but bridges, firewall rules, taps and system units cannot. A user's spawnah would support only part of the spec, so spawnah runs as root only |
