# Spec

[`examples/lab.toml`](../examples/lab.toml) is an example. Container keys are in [Containers](containers.md). Every
other key:

| Key | Default | What |
|---|---|---|
| `project` | required | Scopes everything the spec creates. Letters and digits, starting with a letter |
| `auth_file` | none | A registry login file for pulling private images. See [images](images.md) |
| `env.ENV.network.NAME`, `env.ENV.vm.NAME` | none | A network or VM of environment `ENV`, with the same keys as `network.NAME` and `vm.NAME`. It is the project's `ENV-NAME`, so names repeat across environments. See [environments](usage.md#environments) |
| `vm_template.NAME` | none | Keys VMs share: any of a VM's but `template`. `{name}` in its strings is the name of the VM that uses it. See [templates](usage.md#templates) |
| `vm.NAME.template` | none | A `vm_template` whose keys the VM has, under its own. Tables in both are merged key by key; any other key of the VM's, a list included, is in place of the template's. `spawnah config` prints the result |
| `network.NAME.mode` | `nat` | `nat`: guests reach the outside through the host, as the host. `routed`: the same with their own addresses, and the outside reaches them. `isolated`: guests reach nothing but each other, and only the host reaches them. `switch`: a bridge with no subnet, DHCP or guard. See [networks](networks.md) |
| `network.NAME.isolate_guests` | `false` | The VMs on the network cannot reach each other, only the host and what the mode allows beyond it |
| `network.NAME.block` | none | What the guests of a `nat` or `routed` network may open no connection to: IPv4 networks, `"private"` and `"host"`, as `["private", "host", "192.0.2.0/24"]`. The DNS servers DHCP gives them stay in reach. Changing it restarts the network and the guests on it. See [what guests may reach](networks.md#what-guests-may-reach) |
| `network.NAME.default_route` | `true` | `false`: DHCP gives no router, for a guest whose default route is on another card. Only on `nat` and `routed`. See [networks](networks.md) |
| `network.NAME.subnet` | required | An IPv4 network from /16 to /29. The host takes the first address. None on a `switch` |
| `vm.NAME.image` | required, or `disk_from`, `disk_import` or `uki` | A bootc container image. Another name is a new disk, but for one that [pins the image the VM has](images.md#when-an-image-moves) |
| `vm.NAME.disk_from` | none | A disk file, raw or qcow2, that the VM's disk is a copy of, in place of an image. See [disks from elsewhere](vms.md#disks-from-elsewhere) |
| `vm.NAME.disk_import` | none | The digest `spawnah import` printed for a disk file, in place of an image or `disk_from`. See [imported disks](vms.md#imported-disks) |
| `vm.NAME.upgrade` | `guest` | What a VM that keeps its disk does when its image's tag has moved. `guest`: nothing but a note in the plan, for a guest that runs `bootc upgrade`. `rebuild`: `up` makes it a new disk, and what is on the old one is lost. Changing it restarts nothing by itself, but **if the tag has moved since the disk was built, setting `rebuild` has the next `up` replace the disk**, even if the guest has upgraded itself since and runs the new image. Not `guest` for an ephemeral VM, which is always given a new disk. See [when an image moves](images.md#when-an-image-moves) |
| `vm.NAME.cpus` | `1` | |
| `vm.NAME.memory` | `2G` | At least 256M |
| `vm.NAME.uki` | none | A unified kernel image (`.efi`) the VM boots directly, with no disk, in place of an image. A new file is a restart. See [UKIs](vms.md#ukis) |
| `vm.NAME.disk` | `10G` | At least 4G. A larger one grows the disk the VM has, which restarts it; a smaller one is a new disk. See [a larger disk](vms.md#a-larger-disk). Not for a VM with `uki` |
| `vm.NAME.bridge` | none | A bridge the host already has. See [networks](networks.md) |
| `vm.NAME.networks` | none | Up to 16 networks from the spec, a network card on each. See [several network cards](networks.md#several-network-cards) |
| `vm.NAME.restart` | `on-failure` | When systemd starts the VM again after it stops by itself: `on-failure`, `always` (a guest that powers off is started again) or `never`. Not for an ephemeral VM, which is always started again. `systemctl stop` stops a VM whatever this says, and `up` starts one that is down unless it has `autostart = false`. Changing it restarts the VM |
| `vm.NAME.autostart` | `true` | `false`: not started at boot or by `up`, only by hand. See [VMs started by hand](usage.md#vms-started-by-hand) |
| `vm.NAME.labels` | none | Labels, such as `{ role = "ci" }`, for picking VMs out with `-l`. See [labels](usage.md#picking-out-vms-with-labels) |
| `vm.NAME.depends_on` | none | VMs of the spec whose units start before this one's, at boot and at `up`, and stop after it when the host shuts down. It orders the units only: it does not wait for a guest to be ready, or start a VM that was stopped by hand. A VM waits while one it names is still starting, which for one whose starts are slowed can be minutes, and starts whether or not that one then fails. Changing the list restarts the VM |
| `vm.NAME.mac` | derived from the names | The first network card's MAC address. The same on every start either way |
| `vm.NAME.ip` | from the pool | An address on the VM's first network that is kept for it. Not for a VM whose only card is on `bridge` |
| `vm.NAME.ports` | none | Ports of the host's that lead to the VM, each `"HOSTPORT:PORT"`, with an address of the host's before it or `/udp` after it if need be. Needs an `ip` on a `nat` network. Changing it restarts nothing. See [published ports](networks.md#published-ports) |
| `vm.NAME.cards` | none | The VM's network cards in order, each on a `network` of the spec's or a host `bridge`, with its own `mac` and, on a network, `ip`. In place of `networks`, `bridge`, `mac` and `ip`. See [several network cards](networks.md#several-network-cards) |
| `vm.NAME.console` | `virtio` | `serial`: the console is the guest's first serial port (`ttyS0`; `ttyAMA0` on aarch64) rather than a virtio console (`hvc0`), for a guest whose kernel command line says `console=ttyS0`. Changing it restarts the VM |
| `vm.NAME.log_console` | `false` | Keep what the VM prints on its console in the host's journal. See [the console](vms.md#console--exec) |
| `vm.NAME.tpm` | `false` | A virtual TPM whose state is kept with the disk |
| `vm.NAME.display` | none | `vnc`: a graphics card whose screen QEMU serves as VNC, on a socket only root may open. Changing it restarts the VM. See [the display](vms.md#display) |
| `vm.NAME.smbios` | QEMU's | What the machine says it is: a table of `manufacturer`, `product`, `version`, `serial`, `sku` and `family`. Changing it restarts the VM. See [the machine's identity](vms.md#machine-identity) |
| `vm.NAME.firmware` | `uefi` | `uefi` or `bios`. A BIOS has no Secure Boot. Changing it restarts the VM on the disk it has, so the image must boot either way: a stock fedora-bootc disk does |
| `vm.NAME.secure_boot` | `false` | Boot with Secure Boot enforced, using the firmware's vendor keys |
| `vm.NAME.secure_boot_vars` | none | A file of firmware variables holding your own Secure Boot keys, in place of the vendor's. See [Secure Boot](vms.md#secure-boot) |
| `vm.NAME.ephemeral` | `false` | What the guest writes is thrown away at every stop. See [ephemeral VMs](vms.md#ephemeral-vms) |
| `vm.NAME.max_uptime` | none | The longest an ephemeral VM runs from one start, such as `7h`; at least `1m`. See [ephemeral VMs](vms.md#ephemeral-vms) |
| `vm.NAME.healthy_status` | none | What an ephemeral VM's guest reports when it is in working order. See [ephemeral VMs](vms.md#ephemeral-vms) |
| `vm.NAME.data` | none | The size of a second, persistent disk, at least 64M. See [data disks](vms.md#data-disks) |
| `vm.NAME.install.filesystem` | `xfs` | The root filesystem: `xfs`, `ext4` or `btrfs` |
| `vm.NAME.install.bootloader` | bootc's choice | `grub` or `systemd`. Naming either is a different disk from leaving it out |
| `vm.NAME.install.composefs` | `false` | Install with bootc's composefs backend |
| `vm.NAME.install.kernel_args` | none | Arguments added to the kernel's command line, one per entry, in this order. Reordering them is a different disk |
| `vm.NAME.inject.hostname` | none | |
| `vm.NAME.inject.root_ssh_keys` | none | Public keys, or paths to files of them |
| `vm.NAME.inject.console_autologin` | `false` | See [the console](vms.md#console--exec) |
| `vm.NAME.inject.reboot_on_panic` | `false` | See [panics](vms.md#panics-watchdog--cpu) |
| `vm.NAME.inject.credential_commands` | none | A table of systemd credential names and the host commands that print their values, run before every start. See [credentials](credentials.md#credentials) |
| `vm.NAME.inject.credential_env` | none | A table of environment variables for the VM's credential commands. See [credentials](credentials.md#credentials) |
| `vm.NAME.inject.secrets` | none | A table of names and files encrypted with `systemd-creds`, decrypted in memory for the VM's credential commands. See [secrets](credentials.md#secrets) |
| `vm.NAME.inject.credentials` | none | A table of systemd credential names and the host files that hold their values. See [credentials](credentials.md#credentials) |
| `vm.NAME.inject.files` | none | A table of paths in the guest and the host files written there at every boot. See [files](credentials.md#files) |
