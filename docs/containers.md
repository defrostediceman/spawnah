# Containers

A container runs an OCI image under `systemd-nspawn`, as podman would: the
image's own program, environment and working directory, unless the spec
says otherwise. Everything it writes goes when it stops, except what is in a
bind.

To move a pod from podman, `spawnah convert` writes a spec of it: see
[Convert](convert.md).

```toml
[container.caddy]
image    = "docker.io/library/caddy:2"
binds    = ["Caddyfile:/etc/caddy/Caddyfile:ro",
            "site:/srv:ro",
            "/var/lib/caddy:/data"]
networks = ["lan"]
ip       = "10.50.0.30"
memory   = "256M"
```

| Key | Default | |
|---|---|---|
| `container.NAME.image` | required | The image it runs, such as `docker.io/library/caddy:2`. `up` pulls it with podman and unpacks it |
| `container.NAME.entrypoint` | the image's | Replaces the image's entrypoint, and drops the image's command too, as `podman run --entrypoint` does |
| `container.NAME.command` | the image's | Replaces the image's command: the arguments after the entrypoint, or with none the program and its arguments. The program is looked for in `PATH` |
| `container.NAME.env` | the image's | Added to the image's environment, over a name it has too |
| `container.NAME.env_files` | none | Variable name to host file, read at each start, whose content is its value: for a password. See [variables from files](#variables-from-files) |
| `container.NAME.workdir` | the image's, or `/` | Where it starts, inside the container |
| `container.NAME.user` | the image's, or root | Who it runs as, inside the container. nspawn looks any user but root up with the image's own `getent`, which many small images lack: `up` refuses one with none, and `user = "root"` overrides an image's user |
| `container.NAME.binds` | none | Any number of `HOST:CONTAINER` or `HOST:CONTAINER:ro`, each a file or a directory. A relative `HOST` is from the spec's directory. `CONTAINER` need not be in the image |
| `container.NAME.credentials` | none | Credential name to host file, read at each start, for the program to read from `$CREDENTIALS_DIRECTORY`. A file ending in `.cred` is decrypted with `systemd-creds` first. Only root in the container can read them: `up` refuses them for a program that runs as another user, the image's own user included. Give that one [`env_files`](#variables-from-files) |
| `container.NAME.capabilities` | none | Added to nspawn's own set, by the names of capabilities(7), such as `CAP_NET_RAW` |
| `container.NAME.memory` | no limit | At least 16M |
| `container.NAME.cpus` | no limit | CPU time, such as `0.5` |
| `container.NAME.restart` | `always` | `always`, `on-failure` or `never`. Restarts come after 1 second at first and slow down to one every 5 minutes for as long as it keeps stopping |
| `container.NAME.autostart`, `depends_on`, `labels` | | As for a VM. `depends_on` may name VMs and containers, and they theirs |
| `container.NAME.networks` | none | Up to 16 of the spec's networks, an interface on each. See [networks](#containers-on-networks) |
| `container.NAME.ip`, `mac` | none, derived | As for a VM: the first interface's |
| `container.NAME.ports` | none | Ports of the host's that lead to it, as for a VM. Needs `ip`, on a `nat` network. See [published ports](networks.md#published-ports) |
| `container.NAME.bridge`, `macvlan`, `ipvlan`, `interface` | none | At most one: an interface on a network of the host's. See [the host's networks](#containers-on-the-hosts-networks) |
| `container.NAME.address`, `gateway` | | That interface's address, such as `192.168.1.50/24`, or `"dhcp"`; required. And its default route, which DHCP brings itself. See [an address by DHCP](#an-address-by-dhcp) |

- The image is pulled and unpacked once per digest, under
  `/var/lib/spawnah/images/trees`, and containers of the same image share
  it. It is never written: each container has a layer over it, in memory,
  that goes when it stops or restarts. Write what must last, and anything
  large, to a bind. This needs an overlayfs that can be ID-mapped: Fedora
  45's release kernel, 7.2.11, cannot, and no container starts; 7.3.9 can.
- What the image declares beyond its program, environment, working directory
  and user is not used: its `VOLUME`s are not made, so give each a bind, and
  its `EXPOSE`d ports are not published: `ports` names those to. A container is reached at its own
  address on a network, below, or shares the host's.
- `spawnah export` keeps these rules: its container reads the image's own
  values on the host, from the image its first start unpacked, and puts them
  together with the spec's as above. See [export.md](export.md).
- A tag is looked up at each `plan`, `up` and `refresh`, as for a VM. One
  that has moved restarts the container on the image as it now is: an
  update, not a replace, since the container keeps nothing. A name with a
  digest in it never moves, and a `localhost/` one is not looked up.
- `spawnah refresh` does that restart unattended, for a running container
  whose image is all that has moved, so the timer in [VMs](vms.md) keeps
  containers on the current image too, one started by hand included. One
  that is stopped stays so, and any other change to it is left to `up`. Each
  container is restarted on its own, after the VMs' new disks: one that
  cannot be stops neither the VMs nor the others, and `refresh` exits 1.
- With no `networks` it shares the host's network: what it listens on, the
  host listens on. It cannot listen on a port below 1024 there, 80 and 443
  included: root in the container is not root on the host, and the host's
  network is not the container's to open. Give it a network for those.
- Its users are its own, mapped onto an unprivileged range of the host's,
  root included, without a file of the image being changed.
- A writable bind is mapped the same way, so a host file of user N is user
  N's inside. Give the host's side to the user the program runs as in the
  container, with tmpfiles.d for instance: spawnah chowns nothing.
- nspawn's small init is PID 1 and the program PID 2, so that stopping the
  unit stops the program with SIGTERM, as for any service, and waits for it.
- `sudo spawnah exec NAME` runs a shell in the running container, and
  `sudo spawnah exec NAME COMMAND ARG...` a command, as `podman exec` does:
  in its namespaces and its cgroup, so its memory limit holds and a stop
  ends it, as the user its program runs as, in the program's directory and
  with its environment. A program that writes its title over its
  environment, as nginx and postgres do, has none left to give: the command
  then gets only nspawn's default `PATH`. `-u root`, or `-u 1000` or
  `-u 1000:1000`, runs it as another user. It ends with the command's exit
  status. A shell needs the image to have `/bin/sh`; a distroless one has
  none, but any program it has runs. The command never gets your terminal:
  on one it gets a terminal of
  its own whose bytes spawnah copies, so nothing left running in the
  container can read what you type after it ends. It is not confined as the
  program is: nspawn's limits on capabilities and system calls are not
  applied to it, only the container's namespaces and its user mapping, so
  root in the container is still not root on the host. As with podman,
  `-t` gives it a terminal even when spawnah is not on one, and `-i` pipes
  even when it is; `-it` is the same as neither, on a terminal.
- `spawnah logs NAME` prints what the container's program has printed, from
  the journal, as `podman logs` does: `--follow` (or `-F`; `-f` is the spec
  file's) goes on, `-n 50` gives the last 50 lines, `--since -1h` or
  `--since today` only what came since, and `-t` when each line came. It is
  the journal's to allow: root, or a member of `systemd-journal` or `wheel`.
  For a VM it is `systemd-vmspawn`'s, and its console's with
  `log_console = true`.
- `spawnah ps` lists the VMs and containers that are up. `sudo spawnah ps
  NAME`, or `sudo spawnah top NAME`, lists the processes in a container,
  as `podman top` does: their PID and user as the container numbers them,
  processor time, memory and command line, read from the host's `/proc`,
  so an image needs no `ps` of its own. `--json` prints them for a program.
- `sudo spawnah cp SRC DEST` copies a file or a directory between the host
  and a running container, one side written `NAME:PATH`, as `podman cp`
  does: `spawnah cp Caddyfile web:/etc/caddy/`, `spawnah cp web:/var/log
  ./logs`. Into a directory that is there it copies into it, otherwise as
  that name; `SRC/.` copies what a directory holds. A host path that starts
  with the name of a container is written `./web:x`.
  - `PATH` is followed as the container follows it, links and all, so it
    leads nowhere outside the container. Below it nothing is followed: a
    link is copied as a link, and one where a copy goes is replaced, not
    written through.
  - On the container's side it acts as the container's root, without root's
    rights over files: what it copies in belongs to that root, and what that
    root could not read, such as a file of mode 000, is left out and named
    at the end, with exit status 1. Devices, pipes and sockets are left out
    too, and so is what changed in the container while it was copied. A
    container whose init is not in the user namespace nspawn gave it is
    refused.
  - Modes are kept, but what it makes on the host is made by root and is
    writable by no one else; a directory that is there keeps its own mode.
    A file that is there is replaced, not written into, so it is root's
    after, with the mode it was copied with.
  - A file is copied as large as it was when it was looked at, holes kept:
    one the container goes on writing to is not followed. Ctrl-C ends a
    copy where it is, and leaves what was copied so far; a second ends
    spawnah at once.
  - The host's side is followed as root follows it: name a host path that
    the container cannot change, not one in a bind it writes to.
  - What is copied in is in the container's layer in memory, and goes when
    it stops: copy into a bind what must last. A VM's files are not reached
    yet.
- Its unit starts the mounts its binds and credential files are on, from
  `/etc/fstab` or a `.mount` unit, and waits for them. While one is not
  there the container does not start, and its `restart` policy tries again:
  with `restart = "never"` it stays down until it is started. One that systemd
  skips, as a `Condition…=` of its unit is not met, is not waited for. A
  mount that goes later does not stop it. A share mounted by hand is not
  known to systemd, so nothing waits for it. VMs do the same for the files
  they read. A unit from an older spawnah has this once `up` next writes it.
- `destroy` leaves its binds as they are, and removes the unpacked image
  once no container runs from it. Changing a setting restarts it.
- A new version of spawnah that runs containers differently shows each in
  the plan as an update, "rendered differently by this version of spawnah",
  and `up` restarts it once. This version does: a container stopped just
  after it started used to take a minute to stop and fail its next start.
- A VM and a container may not have the same name: both are machines.
- Not yet: devices such as GPUs, seccomp changes.

## Variables from files

What `env` says is in the container's unit and on `systemd-nspawn`'s command
line, where every user of the host can read it. For an image that takes a
password only from its environment, name a file instead:

```toml
[container.db.env_files]
POSTGRES_PASSWORD = "/etc/spawnah/db-password"
API_KEY           = "/etc/spawnah/api-key.cred"
```

- The value is what the file holds, less one newline at its end; any other
  is part of it. It is text: a file with a NUL byte, or more than 128 KiB, is
  refused. `up` and `plan` [check](usage.md#what-up-would-refuse) that each
  file is there, and what a plain one holds.
- systemd reads the files at every start, as root, so a restart is enough
  for the program to have what a file holds now. `plan` sees a changed name
  or path and never the content, and shows no change when only that differs.
- A file ending in `.cred` is decrypted with `systemd-creds` first, as for
  [credentials](credentials.md#secrets): encrypt it with the variable's name
  as its `--name`.
- The value is in no unit, command line, plan, `inspect` or log of
  spawnah's. It is in the environment of the program, which root on the host
  can read, and in the container root and the program's own user; `spawnah
  exec` gives it to its commands, as it does the rest. For a program that
  runs as root and can read a file, `credentials` shows it to less.
- It is over the image's own value for that variable. A name in `env` or
  `credentials` too is refused, and so is one that `systemd-nspawn` reads
  itself, such as `PATH` or one starting with `LD_` or `SYSTEMD_`: set those
  in `env`.
- A path must not have a space, a backslash or a `%` in it.
- `export` refuses such a container: a `.nspawn` file can hold only the
  values themselves.

## Containers on networks

```toml
[container.web]
image    = "docker.io/library/busybox:1"
command  = ["httpd", "-f", "-p", "80", "-h", "/home"]
networks = ["lan"]
ip       = "10.50.0.30"
```

A container with `networks` runs in a network namespace of its own, made
before it starts and taken away when it stops, and is on those networks the
way a VM is:

- It has an interface on each, `eth0` on the first and so on, which is a
  port of the network's bridge. The network's firewall and
  `isolate_guests` hold it as they hold a VM's card.
- spawnah asks the network's DHCP server for each interface's address
  before the program starts, as the program has nothing in it to ask, and
  asks again at each start. Nothing renews it while it runs. After the
  lease's hour the address is still not given to anyone else for as long
  as the container's port is up, and it can be once the container has
  stopped. Give the container `ip` to keep its first address whether or
  not it is running; with it, a start waits for that address.
- Each network with a way out gives it a default route, unless it has
  `default_route = false`; the first one's is preferred.
- It has no address of the host's: it is reached at its own, as a VM is,
  from the host, from VMs and containers on the same network, and from
  outside as the network's mode allows.
- Its DNS servers are the ones the host's `systemd-resolved` uses, from
  `/run/systemd/resolve/resolv.conf`; `up` refuses one on networks without
  that file. One on `isolated` networks only, which could reach no server,
  is given none.
- A container joining or leaving a network changes nothing else: the
  network, and the VMs and containers already on it, keep running. Its
  daemon reads the containers on it as it does VMs.
- The namespace lets an unprivileged program listen on ports below 1024 and
  ping. Root in the container is an unprivileged user on the host and has
  no say over the namespace otherwise: it cannot change its addresses or
  routes, and `CAP_NET_ADMIN` or `CAP_NET_RAW` in `capabilities` do not
  apply to it.

## Containers on the host's networks

```toml
[container.web]
image   = "docker.io/library/busybox:1"
command = ["httpd", "-f", "-p", "80", "-h", "/home"]
macvlan = "enp1s0"
address = "192.168.1.50/24"
gateway = "192.168.1.1"
```

One of these puts the container on a network the host is on, beside any
`networks` of the spec's:

| Key | The container's interface |
|---|---|
| `bridge = "br0"` | A veth whose host end is a port of the host's bridge `br0` |
| `macvlan = "enp1s0"` | A macvlan on the host's NIC: on that NIC's network with a MAC of its own, derived from the names and the host |
| `ipvlan = "enp1s0"` | An ipvlan on the host's NIC: on that network under the NIC's MAC, for a network that allows one MAC per port |
| `interface = "enp5s0"` | The host's NIC itself, taken from the host while the container runs and given back, down, when it stops |

- It has the fixed `address` and, with `gateway`, a default route through
  it, which is preferred to the spec's networks'. Choose an address that
  network's DHCP server does not give out, or have that server give it one
  with [`address = "dhcp"`](#an-address-by-dhcp).
- Its interface is `eth0` after the spec's networks, `eth1` after one, and
  so on; a NIC moved in keeps its name, which must not be one of those.
- `up` refuses to take a NIC the host's default route goes through, or one
  that is a port of a bridge or a bond, and so does each start. A NIC one container takes may not
  be used by anything else in the spec, and no NIC may carry both a
  macvlan and an ipvlan. The address must not be in one of the spec's
  networks, nor another container's.
- One with neither `gateway` nor a spec's network with a way out and a
  default route is given no DNS servers, as one on `isolated` networks is.
- A macvlan cannot reach the host on the same NIC, nor the host it: the
  kernel passes nothing between them. Use `bridge` for a container the host
  must reach, or give the host a macvlan of its own on the NIC.
- spawnah's firewall is not on these networks: the container is reached
  there as the network allows.

### An address by DHCP

```toml
[container.camera]
image   = "docker.io/library/busybox:1"
command = ["httpd", "-f", "-p", "80", "-h", "/home"]
macvlan = "enp1s0"
address = "dhcp"
```

The network's DHCP server, often the router, gives the container its address,
default route and DNS servers. A small systemd-networkd in the container's
network namespace asks for them before the program starts, and renews them
while it runs. It works with `bridge`, `macvlan`, `ipvlan` and `interface`.

- The host needs `/usr/lib/systemd/systemd-networkd`, from the
  systemd-networkd package. The host's own need not run, and it is not
  touched: the container's sees only that namespace and its own settings.
- `gateway` is refused with it, as the lease brings its own, and so is
  `ports`, as with `gateway`.
- The server sees the name `PROJECT-NAME`. It knows the container by its MAC,
  or an ipvlan, which has its NIC's MAC, by a client ID made from the names
  and the host. Both stay the same, and a stop does not give the lease up, so
  the container has the same address at each start for as long as the server
  keeps it. To be sure of one, reserve it on the server.
- `spawnah status` shows the address it has now. For a container that has
  `networks` too it shows only the one on the first of those. The container's
  log has this one at each start.
- A start waits up to 30 seconds for an address. With none it fails, says "no
  DHCP server on enp1s0 gave it an address", and is tried again as `restart`
  says: with `restart = "never"` it stays down until it is started.
- With spanning tree on, a bridge passes nothing from the container at first,
  for twice its forward delay: 30 seconds by default. Each start waits for
  that before it asks. Turn spanning tree off on a bridge that needs none, or
  give it a short delay, such as `ForwardDelaySec=2` in its `.netdev` file.
- With `interface` a start waits up to 75 seconds, as the switch may hold the
  NIC's port back in the same way each time it comes up.
- If the server goes away the container keeps its address until the lease
  ends. It then has none, as the address may be given to another, but keeps
  running and gets one again once a server answers. Meanwhile `status --check`
  says so, and `spawnah status` says `no lease yet` where it shows this
  address.
- Its `/etc/resolv.conf` has the lease's DNS servers and follows them when
  they change. Many programs read it only as they start. With none in the
  lease it has the host's, if it has a default route. The lease's search
  domain is not used. A file you bind to `/etc/resolv.conf` is used instead.
- Its address must not be in the subnet of one of the container's `networks`.
  That is known only once there is a lease, so a start then fails and says so.
- Its networkd is `spawnah-dhcp@PROJECT-NAME.service`, which starts and stops
  with the container. `journalctl -u spawnah-dhcp@PROJECT-NAME` shows what
  the server gave it. If it dies it is back within seconds and asks again. The
  container keeps its address if the server answers.

### One container on a VLAN

Name the host's interface for that VLAN in place of the NIC:

```toml
[container.camera]
image   = "docker.io/library/busybox:1"
command = ["httpd", "-f", "-p", "80", "-h", "/home"]
macvlan = "enp1s0.20"
address = "192.168.20.50/24"
gateway = "192.168.20.1"
```

- The switch port has to carry the VLAN tagged. The container sees untagged
  frames, and nothing of the NIC's own network or its other VLANs.
- `ipvlan` and `interface` take such an interface as well, and `bridge` a
  bridge of the host's with it as a port.
- With no `networks` of the spec's, that VLAN is the only network it is on.
- `address = "dhcp"` in place of `address` and `gateway` asks the VLAN's own
  DHCP server.

spawnah does not make that interface: the host does, at boot, and a start
waits for one that is late. With systemd-networkd, VLAN 20 on `enp1s0`, with
no address for the host there, is three files:

```ini
# /etc/systemd/network/25-vlan20.netdev
[NetDev]
Name=enp1s0.20
Kind=vlan

[VLAN]
Id=20
```

```ini
# /etc/systemd/network/25-vlan20.network
[Match]
Name=enp1s0.20

[Network]
LinkLocalAddressing=no
IPv6AcceptRA=no

[Link]
RequiredForOnline=no
```

```ini
# /etc/systemd/network/10-uplink.network.d/vlan20.conf
[Network]
VLAN=enp1s0.20
```

The last adds the VLAN to the NIC: its directory is named after the
`.network` file that `networkctl status enp1s0` shows for it. Without the
second, the interface is made but stays down. `networkctl reload` applies
them. A `.link` file cannot make a VLAN, but can give the NIC a fixed name.
