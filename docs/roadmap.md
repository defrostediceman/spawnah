# Scope and roadmap

What spawnah is for, what feedback it has taken on, and what it has turned down.

## Scope

spawnah makes one host's VMs and virtual networks match a TOML file. These choices are fixed, and requests are judged against them:

- VMs run under `systemd-vmspawn`. There is no second backend.
- spawnah creates its own networks: a bridge over netlink, an nftables table of its own and its own DHCP server.
- The spec is the only interface for changing things. There is no imperative command set beside it.
- No state file. What exists is read back from the units spawnah wrote.
- Nothing is needed from the host beyond systemd, KVM and podman.

A request that fits is added. A request that needs one of these bent is deferred or declined, and the reason is recorded here.

## Feedback taken

From the operators of a libvirt host moving to spawnah (4 ephemeral CI runners and 1 agent VM, all bootc), and from the maintainers of the tool they used before.

### Hardening, before anything new

| Item | Why |
|---|---|
| A spec with no resources does not delete a project's resources through `up` | A mistyped file must not empty a host |
| Plan lines say why: which setting changed | A bare "update" or "replace" cannot be reviewed |
| Errors are one cause line and one `hint:` line; a backend's own output only with `-v` | Raw podman output buried the cause |
| Refusing to destroy data without an answer names the flag that allows it | Unattended runs must fail clearly |
| `status` says when a VM has no lease yet | "Is it up?" needs an answer without a guest agent |
| `spawnah check`: each host prerequisite, ok or failed, without root | Problems surface before `up` |
| What a guest kernel panic does to the VM's unit is known and handled | A hung guest must not stay "active" for ever |
| Docs: match guest NICs by MAC or type, not name; credentials are readable by the whole guest | Both bit the previous tool's users |

### Features for the first workload

All fit the scope: they are things vmspawn, bootc or spawnah's own DHCP server already do.

| Item | How it fits |
|---|---|
| Fixed addresses: a VM's `mac` and `ip` reserved in DHCP | spawnah serves DHCP, so a reservation is a pool entry. A reservation must lie inside the network's subnet and is taken out of the dynamic pool |
| Credentials from files, by name | vmspawn's `--load-credential`. Never on a command line or in plan output |
| Ephemeral root: every boot starts from the pristine image | vmspawn's `--ephemeral`, with the unit restarting on a clean exit |
| One persistent data disk per VM, kept across rebuilds | vmspawn's `--extra-drive`. `destroy` says it is deleted |
| Private images: an auth file for pulling | podman's `--authfile` |
| bootc install options: filesystem, composefs, boot loader, kernel arguments | Arguments to `bootc install` |
| A moved image tag is noticed | Resolve the digest at plan time and show the rebuild as a plan line |

### Needs a decision

| Item | Question |
|---|---|
| A host command run before each boot, to refresh a credential file (single-use runner tokens) | It is one `ExecStartPre=` line, but it makes the spec run arbitrary commands as root. A fixed, narrower form may be better |

### Later

In scope, not needed yet.

| Item | Note |
|---|---|
| Several networks per VM | vmspawn makes one tap per VM today |
| DHCP classless static routes; forwarding without masquerade | Small additions to the DHCP server and the firewall table |
| Pruning cached base disks | Must count every user of a disk by asking the units, never by inferring from files |
| BIOS guests | vmspawn has `--firmware=bios`; untested |
| Using an existing qcow2 disk | vmspawn reads qcow2; adopting a disk spawnah did not build needs its own rules |

### Declined

| Item | Reason |
|---|---|
| Attaching VMs to bridges another tool owns | spawnah creates its networks. A bridge it did not make is one it cannot reason about or clean up |
| A VNC console | vmspawn offers a serial console or a local window, not a remote display. `spawnah console` is the console |
| Snapshots, export to other formats | Not part of making a host match a spec |
| Other backends (libvirt) | The scope |
| Imperative commands beside the spec | Two ways to change a host means two things to keep correct |
