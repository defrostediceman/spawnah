# Using spawnah

```bash
spawnah plan    -f lab.toml           # what would change
spawnah up      -f lab.toml           # make the host match the spec
spawnah refresh -f lab.toml           # only ephemeral VMs & running containers whose image has moved
spawnah status                        # every installed project's state and addresses
spawnah status  -f lab.toml           # one spec, including absent resources
spawnah status --check                # only what is wrong, for a timer; also with -f
spawnah ps                            # every installed VM and container that is up
spawnah ps      -f lab.toml [web]     # one spec, or the processes in one; also top
spawnah exec    -f lab.toml -it web   # a shell in a VM or container, or a command after its name
spawnah restart lab/vm.web            # with no spec, by the name spawnah ps shows: lab/vm.web, vm.web or web
spawnah logs    -f lab.toml -F web    # what it printed, and goes on printing
spawnah stats   -f lab.toml           # processor, memory and disk each one uses
spawnah inspect -f lab.toml web       # all spawnah knows of it, as JSON
spawnah config  -f lab.toml           # the spec as spawnah reads it, templates filled in
spawnah export  -f lab.toml           # the spec as plain systemd files, for a host without spawnah
spawnah export  -f lab.toml -o DIR    # write them under DIR, a new directory
spawnah convert web.yaml > web.toml   # podman's kube YAML as a spec; - reads standard input
spawnah cp      -f lab.toml FILE web:/etc/   # a file or directory, either way
spawnah stop    -f lab.toml web       # also start and restart
spawnah stop --until-boot web         # down now, up again when the host next boots
spawnah down    -f lab.toml           # stop everything, keep disks
spawnah destroy -f lab.toml           # remove everything, disks included
spawnah check                         # does this host have what spawnah needs?
spawnah images                        # cached disks; also images prune and images rm
spawnah import  FILE                  # a disk file, kept by its digest for disk_import
spawnah completion bash               # a shell's completion script; also zsh and fish
```

The RPMs install completion for bash, zsh and fish, and `man spawnah`.
Installed otherwise, load a shell's from `spawnah completion`, as
`source <(spawnah completion bash)` in `~/.bashrc`.

`plan` exits 0 when the host matches the spec, 2 when it does not and 1 on
error, or when `up` [would refuse the plan](#what-up-would-refuse).
`status --check` likewise exits 2 when something is
[wrong](#checking-for-trouble). Everything but `plan`, `status`, `logs`, `stats`, `inspect`, `config`, `export`, `convert`, `check` and `ps`
without a name needs root. `export` is described in [Export](export.md), and
`convert` in [Convert](convert.md). `up` and
`destroy` ask before anything that loses data (replacing or deleting a VM's
disk) unless given `-y`, and change nothing if the question goes unanswered.
Asked or not, they say how many VMs lose their disks and which.
`destroy` also removes the data disks of VMs that are gone, and names them
and asks about them the same way.
`up` refuses a spec that defines no resources while the project has some on
the host: removing everything is what `destroy` is for. A VM that cannot be
made or started does not keep `up` from the VMs after it: they are done, the
failures are named at the end and `up` exits 1. No network is removed in a
run where a VM failed, since that VM may still be on it. A network that
fails, or a VM that cannot be deleted, stops `up` there.

### What `up` would refuse

What can be seen to be wrong before anything is changed stops `up` before it
starts, and before it asks: all of it is said at once, each with what to do
about it. `plan` says the same after the plan, and exits 1:

```
   ~ vm.web  update: cpus, credentials (restarts the VM, disk kept)

Plan: 1 to update.
vm.web: credential "app.key": /etc/lab/app.key is not a file that is there
hint: create it, or take the credential out of the spec
vm.web: the host has no interface br0
hint: bridge names a bridge the host already has; spawnah does not make it
spawnah: up would refuse this plan on this host: 2 problem(s), above
hint: only this host was checked, as it is now; plan a spec for another host there
```

- Checked are the resources the plan changes: their credential files and
  secrets, a container's [`env_files`](containers.md#variables-from-files),
  and that encrypted ones decrypt; `inject.files`; that the program
  of a credential command is there and only root can change it; the data
  disk's size; imported disks; host bridges; a container's binds, NIC and
  DNS; that no other guest has a [published port](networks.md#published-ports)
  and no program on the host listens on it; that no other network has a
  network's bridge name. So are the spec's
  `auth_file`, a spec with nothing in it, and that only root can change
  spawnah itself, which the units run.
- No credential command is run, and nothing in a credential or a variable's
  file is printed: an encrypted one is decrypted to `/dev/null`.
- **It is this host that is checked.** A spec for another host, planned here,
  is held to the files and bridges here.
- What only root can see is not checked when `plan` is run by someone else. A
  note says what that was for each resource, and `plan` does not then exit 1
  for it: `sudo spawnah plan` checks everything.
- It is what is wrong now that is found: an image that will not pull, or a VM
  that will not start, is only found by `up`.

A unit that was changed by hand since spawnah wrote it is no longer what the
spec asks for: the plan shows it as an update, and `up` writes it again and
restarts what it runs. One that was kept from starting at boot with
`systemctl disable` shows as `enable`, and `up` enables it without a restart.
Units written by an older spawnah are not checked until they are next
written.

A new version of spawnah may write a network's unit in another way, or two
parts of a VM's: what is about its data disk, and what keeps QEMU from
hanging as it starts. The plan then shows an update of
the `unit file`, once: `up` or `refresh` writes it again, and restarts neither
the network, what is on it, nor the VM. `refresh` does so for one that is down
too, and leaves it down. The rest of a VM's unit, and a container's, is written
the new way when it is next written for another change.

The spec is `spawnah.toml` in the current directory unless `-f` names
another. Where neither is there, `exec`, `logs`, `start`, `stop`, `restart`,
`inspect`, `cp`, `top`, and `ps` and `stats` with a name, look for the names
among what is installed on the host, whichever project it is of. A name is as
`spawnah ps` shows it: `web`, `vm.web` or `container.web`, or any of those
after the project's, `lab/vm.web`. One installed more than once has to be
told apart that way, all the names of one command have to be of one project,
and one that is not found stops the command before it does anything. A spec
named with `-f` that is not there, or a spec with a mistake in it, is an
error all the same. `start` and `restart` go by the `autostart` the unit was
made with, and refuse one whose unit an older spawnah wrote without recording
its settings. `stats` without a name, and `plan`, `up`, `refresh`, `down` and
`destroy`, always need a spec. The names with `vm.`, `container.` and the
project's in front work with a spec too.

`stop`, `start` and `restart`, each with the names of VMs and containers,
act on those alone, as podman's commands of those names do. `stop web` is
`down` for `web`: it stays stopped, at boot too and through `refresh`, until
`start web` or `up` starts it, and the plan shows it as one to start unless
it has `autostart = false`. `start` and `restart` have it, and the networks
it is on, start at boot again, unless it has `autostart = false`; `restart`
starts one that is stopped. A VM held back for being in trouble is not made
to wait (see [`healthy_status`](vms.md#ephemeral-vms)). Each runs its unit as `up` last wrote it, and
none builds anything: a VM or container that `up` has not made yet, or
whose disk or unpacked image has gone, is refused. One that fails does not
keep the others named from being done, and the failures are named at the
end. Restarting an ephemeral VM gives it a new root.

`stop --until-boot` stops them and leaves them to start when the host next
boots, for work on the host or a guest that a reboot ends. Until then they
stay stopped as after `stop`, an ephemeral VM and one with
`restart = "always"` too: `refresh` does not start them, and `status --check`
does not call them wrong. The plan shows them as ones to start, and `up` and
`start` start them, after which nothing of the stop is left. One that does
not start at boot, for `autostart = false` or an earlier `stop` or `down`, is
stopped and not made to, which the output says. A plain `stop` after it has
one stay down at boot too. `start` and `restart` do not take the flag, nor
does the [API's](api.md) `Stop`.

`stats` shows what each VM and container that is up uses, or those named,
as `podman stats` does: processor (100% is one processor kept busy), memory
against its limit, disk read and written, and a container's processes. It is
redrawn every two seconds until Ctrl-C; `--no-stream` shows it once, and
`--json` prints it once for a program. Without names, one that starts while
it runs is shown from the next refresh; with `-l`, only those with the
labels. The figures are the host's, for the unit: a VM's memory is the guest
memory it has touched, the emulator's own and what the host caches of its
disk, so it can go past the VM's `memory` it is shown against; its disk
figures are what reached the host's disks, so reads the host had in its
cache do not count. A container with no `memory` is measured against the
host's. Network traffic is not shown.

`inspect`, with the names of VMs, containers or networks, prints all spawnah
knows of each as a JSON list, as `podman inspect` does. A name is a VM or
container before a network of the same name; `network.lan` or `vm.web`
says which, and finds one the spec no longer has too. One it cannot find is
said, and the others are shown. For each: what `status` shows
of it, its unit and unit file, its machine name, whether it starts at boot,
whether its unit was edited by hand, the image digest and the cached disk or
unpacked image it came from, a VM's disk, and `spec`, what `up` last made it
from. That is what it runs as now, which a spec edited since may no longer
ask for: `plan` shows the difference. `--format` prints each through a Go
template over the same names, in lower case:

```
spawnah inspect --format '{{.state}} {{.address}} {{.spec.memory}}' web
```

Every name is there, empty if it has nothing; one under `spec` that is not
set prints `<no value>`, as does all of `spec` for a unit an older spawnah
wrote. Run as root, `notes` also says when a VM's disk or a container's
unpacked image has gone.

`plan --json` and `status --json` print the same as JSON, for a program to
read. A plan has `actions`, each with its `id`, `kind`, `name`, `op`
(`create`, `update`, `replace`, `refresh`, `delete` or `start`), the
`changes` behind it if any, and whether it `loses_data`, and for an image
that has moved the digests it moved between, `image_from` and `image_to`;
`moved_images`, the same for the images that have moved and are [left to their
guests](images.md#when-an-image-moves), if any; and
`unchecked_images`, how many images could not be looked up; and with `-l`,
`held_back`, how many changes it left out. `problems` is [what `up` would
refuse](#what-up-would-refuse), each with its `message`, its `hint` and the
`id` of its resource, `""` for the plan as a whole; it is `[]` when there is
nothing. `not_checked` lists the checks left out for want of root, if any,
each with an `id` and `what`. A status has the
`project` and its `resources`, each with its `id`, `kind`, `name` and `state`,
and where there is one its `restarts`, `address`, `mac`, `subnet` and `notes`,
and `unread`, a list of what was left out for not being this user's to read,
`address` or `trouble`: a running VM with no `address` has no lease yet,
unless `unread` has it. Notes about a plan still go
to stderr.

## Picking out VMs with labels

`-l key=value` limits `plan`, `up`, `refresh`, `down`, `destroy` and `status`
to the VMs with that label, under `vm.NAME.labels`, and the networks they are
on. Given more than once, a VM needs all of them.

```toml
[vm.runner1]
image  = "quay.io/example/runner:1"
labels = { role = "ci" }
```

```sh
spawnah up -l role=ci         # only the CI VMs
spawnah destroy -l role=ci    # only those, disks and all; never a network
```

- Nothing outside what is picked out is deleted, stopped or changed. A VM
  taken out of the spec is not picked out by any label, so only a run
  without `-l` deletes it.
- A network the picked VMs are on is made or started if it has to be, and
  otherwise left as it is: a change to it restarts every VM on it. The plan
  says what it left out, and does not then say the host matches the spec.
- `-l` that is not `key=value`, or that picks out no VM, is refused.
- Labels change nothing about a VM: adding or changing one restarts nothing.

## Environments

The same VMs several times over, as staging and production for instance,
go in environments, each with names of its own:

```toml
project = "lab"

[network.link]            # the project's, for every environment
mode = "switch"

[env.staging.network.lan]
subnet = "10.70.0.0/24"

[env.staging.vm.web]
image    = "quay.io/example/web:1"
networks = ["lan", "link"]

[env.prod.network.lan]
subnet = "10.71.0.0/24"

[env.prod.vm.web]
image    = "quay.io/example/web:1"
networks = ["lan", "link"]
```

- A VM or network of environment `staging` named `web` is the project's
  `staging-web`: in `plan`, `status` and every command that takes a name
  (`spawnah exec staging-web`), in its unit and its machine's name. Its
  name and the environment's together follow the usual rule for a name.
- `networks`, a card's `network` and `depends_on` name the environment's
  own network or VM where it has one by that name, and the project's
  otherwise. So environments can share a network of the project's, and
  each keeps its own `lan`.
- Each VM of an environment has the label `env` set to the environment's
  name. `-e staging` is `-l env=staging`: it picks out that environment,
  with everything `-l` does.
- A name an environment gives that the project already has, such as
  `vm.staging-web` beside `env.staging.vm.web`, is refused.
- Environments hold VMs and networks only. The API takes no `env`.

## Templates

VMs that differ in a few keys, such as a pool of runners, can share the
rest from a template:

```toml
[vm_template.runner]
image          = "quay.io/example/runner:1"
cpus           = 8
memory         = "8G"
ephemeral      = true
healthy_status = "runner registered"
networks       = ["ci"]
labels         = { role = "ci", runner = "{name}" }
inject.hostname = "{name}"

[vm.runner1]
template = "runner"
ip       = "10.60.0.11"

[vm.runner2]
template = "runner"
ip       = "10.60.0.12"
memory   = "6G"                 # in place of the template's
labels   = { pool = "small" }   # beside the template's labels
```

- A VM with `template` has every key of that `vm_template`, and its own
  over them. A table in both, such as `labels`, `install`, `smbios` or
  `inject.secrets`, is merged key by key, at any depth; any other value
  the VM gives, a list included, is in place of the template's. A key of
  the template's cannot be taken away, only given another value.
- Keys are read in any case, but a VM and its template must spell one alike:
  `memory` in one and `Memory` in the other is refused.
- `{name}` in the template's strings, in lists and tables too, is the VM's
  name: for a VM of an environment, the name it has in the project,
  `staging-runner1`. It is not filled in anywhere else, and not in keys.
- What the VM ends up with is a VM as any other: `plan`, `up` and every
  other command see only that, so moving VMs onto a template changes
  nothing on the host. `spawnah config` prints the spec as they see it,
  each VM written out and no templates, which is a spec in its own right.
  Comments, order and layout are not kept, and paths stay as written: a
  relative one is still relative to the directory of the spec it is read
  from.
- A template's keys are checked where they are written, an unknown one as
  `vm_template.runner.imag`. Whether they fit together is checked for each
  VM, and a problem is named by the VM, as `vm.runner1: ...`. A template no
  VM uses is not checked that far.
- `template` is a VM's key, in the project or an environment. A template
  cannot use another. There are none for networks or containers.

## VMs started by hand

`autostart = false` keeps a VM from being started at boot or by `up`. `up`
still makes it, rebuilds it and puts its unit right, and a VM of that kind
that is stopped is not a change in the plan. Start and stop it with
`spawnah start NAME` and `spawnah stop NAME`, or `systemctl` on its unit
(`spawnah-PROJECT-vm-NAME.service`). A change to one that is running
restarts it, as for any VM; one that is stopped stays stopped.

`status` shows each resource's state, how many times systemd has restarted it
since it was last started by `up` or by hand, and its address. For an
ephemeral VM the restarts are mostly its guest powering off. The address of a
VM or container is the one its network has leased it, or `no lease yet` while
it runs without one. A container that is only on a network of the host's shows
its fixed `address`, running or not; with `address = "dhcp"`, the one it has
now. When spawnah knows none, as for a guest
that is stopped or a VM that is only on a bridge of the host's, it is the MAC
of its card, as `mac` and the MAC. `-` is for one with no card of its own. It
is also for a VM that `up` has not made yet, if its first card is on a network
of the spec's. For the whole host and for one spec it is what is installed: an
edit of the spec shows once `up` has made it. Under the table it says what is
wrong with a VM that has credential commands and is not up, or whose guest has
not reported its `healthy_status`, the same for the whole host as for one
spec: for the whole host each is named with its project, as `lab/vm.run1`. As
root, since when it has been in trouble and what last went wrong:

```
vm.run1 has been in trouble since 2026-12-05 11:26:19 (credential runner.token: /usr/local/bin/mint-token: took longer than 30s); it is tried again, more slowly the longer this lasts
```

As another user, only what systemd remembers: a command whose last run
failed, until systemd next reloads its units, and after that a pointer to the
VM's journal. Which VMs' trouble, and whose addresses, it could not read is
said on stderr.

```
RESOURCE  STATE       RESTARTS  ADDRESS
vm.run1   activating  12        mac 52:54:00:12:34:56

vm.run1: the command for credential runner.token failed (exit status 1) at Sat 2026-12-05 11:09:08 GMT; see why with: journalctl -e -u spawnah-lab-vm-run1.service
```

## Checking for trouble

`status --check` prints only what is wrong, a line for each, and nothing
when all is well: for the whole host, or with `-f` and `-l` for one spec or a
part of it. It exits 0 with nothing wrong, 2 with something wrong and 1 when
it could not look. Run it as root: whether a VM is in trouble is not another
user's to read, and with nothing else wrong that is exit 1, not 0. With
`--json` it prints what `status --json` does, only the resources something is
wrong with, their `notes` saying what, and `unchecked`, those it could not
look at.

Wrong is:

- a unit that has failed, whatever it is of;
- a VM in trouble, as above, or one that is not up because a credential
  command failed;
- a VM, container or network whose last run failed and that is waiting to be
  started again;
- a VM or container that keeps failing to start, as one whose data disk is
  missing: after its third restart if it has not been up since the host
  booted, or else once it has not been up for five minutes;
- one whose restart systemd could not carry out, most often because its
  network was not up. systemd does not try it again, nor does `refresh`, even
  once the network is up: `start` or `up` starts it;
- a container that keeps ending, however well, once the wait before it is
  started again is over ten seconds, as it is from its sixth restart;
- a network that is down while a VM or container on it is up or starts at
  boot;
- a VM or container that starts at boot and has not been started since the
  host was;
- a VM that powered itself off, unless it has `restart = "never"`. An
  ephemeral one, or one with `restart = "always"`, is started again, so when
  it is down someone stopped it;
- with `-f`, a resource of the spec that `up` has not made.

Not wrong is a VM or container stopped with `stop`, for good or until the
next boot, `down` or `systemctl stop`, one with `autostart = false` that is
not running, an ephemeral VM between two runs, `max_uptime` ending one
included, one that is starting, and a container that ended well where its
`restart` is `on-failure` or `never`, or that has not been restarted often.

It goes by what systemd and the VM's own note of its trouble say at that
moment, so there are things it cannot tell:

- Who powered a VM off. One shut down from the inside on purpose is told of
  until it is started, or `spawnah stop` says that it is to stay down, for
  good or `--until-boot`. One stopped with `systemctl stop` is taken to be
  down on purpose, though it starts again at the next boot.
- A VM or container that keeps failing, in the moments that it is up. A VM
  with a credential command or `healthy_status` keeps a note of its trouble,
  and is told of all the same.
- Whether what runs in a guest works. `healthy_status` has an ephemeral VM's
  guest say so, but one in its first start is not in trouble before it has
  stopped without saying it.
- Whether a network could publish its guests' [ports](networks.md#published-ports):
  one that could not runs without them, and says so in its journal.
- Whether the host still matches the spec, or a unit was edited: that is what
  `plan` is for.

A timer runs it for the whole host every 5 minutes. The RPM and the system
extension bring it, off until you enable it, and turned off again as the
[refresh timer](vms.md#moving-to-a-new-image) is:

```bash
sudo systemctl enable --now spawnah-check.timer
```

The service fails when something is wrong, and what it printed is in the
journal: `journalctl -u spawnah-check`. `OnFailure=`, in a drop-in, sends the
alert, by a unit of yours:

```ini
# /etc/systemd/system/spawnah-check.service.d/alert.conf
[Unit]
OnFailure=my-alert@%n.service
```

## With systemctl & machinectl

A guest or network is a systemd unit, `spawnah-PROJECT-vm-NAME.service`,
or with `ct` or `net` for `vm`, and systemd's own tools work on it.

**Settings for a whole project** go in a drop-in for the start of the units'
names:

```ini
# /etc/systemd/system/spawnah-lab-.service.d/io.conf
[Service]
IOWeight=50
```

- `spawnah-lab-vm-.service.d` is for the project's VMs alone, and
  `spawnah-.service.d` for every unit of spawnah's on the host, the refresh and
  the check included.
- Limits and weights, such as `IOWeight=`, `CPUQuota=`, `MemoryMax=` and
  `TasksMax=`, take hold of running guests as soon as systemd next reads its
  files. `systemctl daemon-reload` has it do so, and so do an `up`, a
  `systemctl enable` and a new version of the extension. A `MemoryMax=` below
  what a guest uses can kill it.
- What sets how a guest is run, such as `Environment=`, waits for its next
  start.
- `plan` does not look at drop-ins, and `up` leaves them as they are.
- `OnFailure=` in one is run each time a VM or container fails, though it is
  started again.

**A whole project** is stopped, started and read by a pattern:

```bash
sudo systemctl stop 'spawnah-lab-*'
sudo systemctl start --all 'spawnah-lab-*'
journalctl -u 'spawnah-lab-*'
```

- Without `--all`, `start` finds only what is running already. With it, it
  starts what would start at boot. One that `spawnah stop`, `down` or
  `autostart = false` keeps from that stays down, unless it has failed, or a
  guest that does start names it in `depends_on`.
- What `systemctl stop` stopped starts again at the next boot, and `refresh`
  may start it before. `spawnah down` and `spawnah stop` last.

**`machinectl`** knows a VM as `PROJECT-NAME`:

```bash
machinectl list
machinectl status lab-web
sudo machinectl poweroff lab-web   # also pause and resume
```

A VM that is powered off this way is started again if it is ephemeral or has
`restart = "always"`: `spawnah stop` keeps it down. `machinectl reboot` is a
reset button: the guest does not shut down first, and what it had not written
to its disk is lost. Use `spawnah exec web systemctl reboot` or
`spawnah restart`. `machinectl login` and `machinectl shell` do not work on
VMs: use `spawnah exec`.

## Errors

An error is one line for the cause and one `hint:` line for what to do. When a
command spawnah ran is what failed, `-v` adds that command's own output.
