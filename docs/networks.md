# Networks

spawnah serves DHCP on a packet socket, so a host firewall cannot block it. It
takes port 67 on its own bridges only, so another DHCP server, such as
systemd-networkd's, can run on the host's other links.

- On a `nat` network guests can open connections to the outside and to the
  host. Nothing outside can open one to a guest, but by a
  [published port](#published-ports). `block` keeps them from
  [what you name](#what-guests-may-reach).
- On a `routed` network the host forwards between the guests and the outside
  in both directions and changes no address. The outside needs a route to
  the subnet by way of the host, or a guest's packets leave and nothing
  comes back. Guests are still held to their own addresses, as below, and
  nothing of spawnah's stands between the outside and them: what may reach
  the guests is the host's own firewall's to say.
- On an `isolated` network guests reach each other and get addresses, and
  nothing else: not the outside, and not the host. The host can still open
  connections to them, so SSH from the host works. Two things of a guest's
  still reach the host: an ICMP error about a connection of the host's, and
  what it sends on a connection it opened while something had removed the
  rules.
- A `switch` is a bridge and nothing else: no subnet, no address of the
  host's, no DHCP and no guard. Guests use whatever addresses they are
  given, so two switches may carry the same subnet, and a guest may route or
  forward for others. Nothing on a switch reaches the host or leaves it. Its
  cards take a `mac` but no `ip`, and `status` shows its bridge, for a
  capture tool. A container on a switch comes up with no address and must
  set its own.
- Except on a switch, guests on one network can reach each other, unless
  `isolate_guests` is set (below), and each is held to its own addresses. At a VM's port these are dropped: a frame from another MAC than
  its unit gave it; an IPv4 or ARP packet from an address the network has
  not leased or reserved for it; a frame with a VLAN tag; what a DHCP server
  sends; and a DHCP request made in another VM's name. So a guest cannot
  take another's address, answer for it, give up its lease or hand it a
  router of its own.
- That protection has limits. On the networks that have it, IPv6 from a
  guest is dropped, since spawnah is IPv4 only; a switch passes whatever its
  guests send each other. A VM on a bridge of the host's is not held to anything. A VM whose unit was
  written in the last second is not yet held. And if the kernel cannot take
  the rules, the network runs without them and says so in its journal.
- With `isolate_guests = true` the VMs on a network do not reach each other
  at all, in IPv4 or IPv6: not directly, and not by way of the host. It is
  for VMs that share a network only because they share a way out. On a
  `nat` or `routed` network each still reaches the host and the outside, but
  for what is in `block`. On an
  `isolated` one, which already keeps guests from the host, what is left is
  VMs that only the host can open connections to. A network that cannot
  install these rules does not start. Only VMs' own taps are kept apart:
  an interface someone attaches to the bridge by hand is not.
- On a `nat` or `routed` network, DHCP passes on the host's DNS servers as
  they are at each request, so a guest has a change of them when it next
  renews, within half an hour. While the host has none, as when it is
  booting, guests keep the last ones there were and ask again every few
  minutes. If it has had none a quarter of an hour after the network's
  start, they go back to every half hour.
  Only IPv4 servers other than the host's own loopback ones count.
- With `default_route = false` on a `nat` or `routed` network, DHCP gives
  an address but no router and no DNS servers, so a guest with another card
  keeps its default route, and its DNS, there. The network is still on-link, and the host
  still forwards what a guest routes to it. Changing it restarts the network
  and the VMs on it.
- A network's bridge is named `sp-` and a short hash of the project's and
  the network's names, and labelled `spawnah:PROJECT/NETWORK` as its
  interface alias (`ip -d link` shows it). A network whose bridge name
  would be another project's network's is not made, and one whose bridge
  is labelled another's does not start: a clash of the hash would otherwise
  join the two. A bridge an older spawnah made, with no label, is labelled
  at its network's next start; `up` restarts each `switch` network once for
  it, and the VMs on it.
- A VM's `ip` reaches it by DHCP, so the guest must ask for an address in
  the usual way. Giving a running VM an `ip` restarts it.
- Choose an `ip` nothing is using. A VM that already leased it from the pool
  keeps using it until it next renews, up to half an hour, unless restarted.
- A subnet must not overlap any other network the host is on, another
  project's included.
- A network that fails to start, as one may whose host is still booting, is
  tried again for about 20 seconds, and the guests on it wait. After six
  failures in ten minutes it is left down. `up`, or `start` with the name of a
  guest on it, tries it again at once. `systemctl start` is refused until the
  ten minutes are over or `systemctl reset-failed` has been run on it.
- The same limit counts for a network that is up, if its program keeps being
  killed. Once that is left down, the guests on it run on, but with no DHCP
  server: a guest loses its address when its lease of an hour ends. A guest
  that stops meanwhile stays down until `up` or `start`.

## What guests may reach

The guests of a `nat` or `routed` network can open connections to anything the
host can reach: the internet, and also the router, a NAS, the host itself and
its other networks. `block` takes some of that away:

```toml
[network.ci]
subnet = "10.60.0.0/24"
block  = ["private", "host", "192.0.2.0/24"]
```

| Entry | What the guests open no connection to |
|---|---|
| `"private"` | `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10` (carrier-grade NAT, and overlay networks that use it) and `169.254.0.0/16` (link-local, a cloud's metadata server too) |
| `"host"` | The host, at every address it has, the network's gateway among them, and whatever the host sends on elsewhere, such as a port it publishes |
| An IPv4 network | That network. One address is a `/32` |

- New connections are dropped, with no answer, so a program in the guest waits
  until it gives up. Replies pass: the host still opens connections to the
  guests, and so does whatever else could before, by a published port or on a
  `routed` network by their addresses.
- A blocked address is blocked by any way round: at a port of the host's that
  leads there, or on another network of spawnah's. An address of the host's
  that is in a blocked network is blocked too, as its LAN address and the
  gateway are with `"private"`. If the gateway is blocked, the host's programs
  do not get what guests send to everyone, by broadcast or multicast, either:
  they would answer from the gateway.
- Guests on the same network still reach each other, whatever is blocked:
  `isolate_guests` is for that.
- DHCP goes on. The DNS servers it gives the guests stay in reach on port 53,
  UDP and TCP, and on no other port, though they are often on the LAN or are
  the host. They follow the host's within a second. One the host has given up
  stays in reach for another hour, until every guest has renewed its lease. A
  container has its DNS servers from when it started: restart it if the host
  has moved to others. With `default_route = false` DHCP gives no DNS servers,
  and none is let through.
- The rules are in the network's own nftables table, looked at every second and
  put back with the others. A network that cannot install them does not start.
- Changing `block` restarts the network and the guests on it. No connection a
  guest had, such as a UDP one from a fixed port, is a way past the new rules:
  nothing passes on it any more, but for ICMP errors to the guest. The same
  holds for what guests opened while something had removed the rules, and for
  what they opened to a DNS server that is none any more.

It has limits:

- It holds what comes in by this network. A VM with another card, on a network
  that blocks less or on a host bridge, goes round it by that card, and so can
  a guest beside it that uses it as a router.
- The DNS servers still answer, so a guest can look up names on the LAN, and
  pass data out in lookups.
- A connection is the guest's if the guest sent first. For UDP the host knows
  that until neither end has sent for a while: by default half a minute, or two
  minutes if it went both ways. It forgets it sooner if something empties the
  kernel's table of connections or, on a `nat` network, if the interface the
  connection left the host by goes down. What the other end sends after that
  opens a new one, on a `nat` network if it comes from the host or by a
  published port, and the guest can reply. Before that it is part of the old
  one, and is dropped if that is blocked.
- A guest can send an ICMP error, with some data in it, to what opened a
  connection to another guest of the network, if it knows the addresses and
  ports of both.
- If a guest is a router, the host can open connections to what is behind it,
  but gets no ICMP errors about them, such as that a packet is too big.
- Over UDP, a program of the host's that listens on every address answers from
  the gateway, also if it was asked at an address that is not blocked. The
  guest can then go on with it at the gateway, though that is blocked. `"host"`
  stops this.
- A `routed` network with no `block` does not have the host keep track of
  connections. If nothing else there does either, such as a firewall, podman or
  a `nat` network, the host does not know who opened those there were before a
  `block`, or while something had removed the rules. What the other end sends on
  one of them over UDP opens a new one, as above. Over TCP it is dropped, as
  below.
- What comes to a guest on a TCP or SCTP connection that the host does not know
  is dropped, or a guest could end a blocked one for the host alone and have it
  back as one of the other end's. So if something empties that table, those that
  were opened to guests end. One that a guest opened goes on once the guest
  sends on it, if what it goes to is not blocked.
- It is IPv4 only. IPv6 is off on the bridges of these networks and what
  guests send of it is dropped, as above.
- Root on the host can do anything, a change of these rules included.

## Published ports

A VM or container with an `ip` on a `nat` network can have ports of the
host's lead to it:

```toml
[container.web]
image    = "docker.io/library/nginx:stable"
networks = ["lan"]
ip       = "10.50.0.20"
ports    = ["8443:443", "192.0.2.1:5353:53/udp"]
```

Each is `HOSTPORT:PORT`, for TCP, or with `/udp` after it, and with an
address of the host's before it to be on that address alone. Without one it
is on every address the host has.

- Only that port of the guest's is opened, and only to connections that came
  by the host's port: its other ports, and its own address, stay shut to the
  outside. The guest sees the address the connection came from.
- They go to the guest's first `ip`. A `routed` network's guests are reached
  at their own addresses, and an `isolated` or `switch` network's are not to
  be reached: `ports` is refused there, and with `default_route = false`. A
  VM on several networks must have its default route on that one, or its
  answers leave another way.
- The host reaches the ports at any address of its own but `127.0.0.1` and
  the rest of its loopback ones: a program on the host uses the host's LAN
  address, or the guest's own.
- Guests on the same network use the guest's own address and port. With
  `isolate_guests` they still cannot reach it, by the host's port or
  otherwise. Guests on another `nat` or `routed` network can use the host's.
- An edit of `ports` alone restarts nothing: the guest's unit records the
  new ones, and its network, which looks at the units every second, puts the
  rules in its nftables table. `plan` says so. `spawnah refresh` leaves the
  edit to `up`, with anything else it would do to that guest. A running guest
  that was kept from starting at boot is enabled again, as by any `up`, and one
  that is stopped or still on its way up is started, never restarted.
  Connections made already go on, by a port that was taken away too, until they
  end. UDP has no end but a pause of the sender's, of up to two minutes. So
  that one that sends on from the same port reaches the guest too, the host
  forgets where such a sender's packets went when a port is published or given
  to another guest, when its rules are put back, and when the network starts.
  Some stay with what had the port before until they pause: one that it was the
  first to send to, and one that it sends to just then. So does a guest of
  another network of spawnah's that has a `block`, even if nothing had the port,
  as this could be a way past that `block`.
  By a port that is only taken away a sender still goes to the guest, for as
  long as it does not pause, if the guest had answered it. If not, what it sends
  is dropped until it pauses.
- A port is the guest's for as long as the guest is in the spec. One that is
  stopped, or has not come up yet, still has it, and a connection fails.
  Rules that something else removes are put back, as the network's others
  are.
- The kernel sends the connections on before any program on the host sees
  them. So `up` refuses a port that a program on the host listens on, or
  that another project's guest has published, and `plan`
  [says so](usage.md#what-up-would-refuse). That goes for an edit that takes
  more of the host's addresses, and for a port whose network was down
  meanwhile. A program in a container on the host's network counts until the
  container has left it: stop the container before the `up` that moves it. A program started later gets
  nothing on it from outside. A port on every address is taken on the host's
  addresses on its other bridges too: publish 53 on one address, or a
  libvirt network made later has no DNS server its guests can reach.
- A firewall of the host's sees these as forwarded connections and not as
  connections to the host, so opening or shutting the port there does
  nothing. firewalld lets them through, unless it has `StrictForwardPorts`
  set; one that drops what is forwarded, as Docker's rules do, drops these.
- IPv4 only, no ranges, and at most 128 on one network, all its guests' taken
  together.
- A network that was started by a spawnah from before `ports` does not know
  of them. `up` waits a few seconds for the rules, and says how to have the
  network's daemon changed over without a restart of the guests.

## A network the host has

A VM can join a network the host already has instead, by naming its bridge:

```toml
[vm.agent]
image  = "quay.io/fedora/fedora-bootc:45"
bridge = "br0"
```

- The bridge can be one another tool made and serves, such as a libvirt
  network's: the VM then gets its address from that tool, by the MAC the
  spec gives it or spawnah derives for it.
- spawnah attaches the VM to the bridge and does nothing else to it: no
  addresses, no firewall rules, and it never removes it. Whatever serves that
  network gives the VM its address.
- The bridge must exist when `up` runs. When the VM starts, at boot for
  instance, it waits 30 seconds for the bridge and is then tried again a few
  times before it is left stopped; with `restart = "never"`, not at all.
- A running VM that comes off the bridge is put back within a few seconds,
  each of its cards by itself, and the VM's journal says so. That is what
  happens when the bridge is removed and made again, or its connection is
  restarted in NetworkManager, with `nmcli con up` alone too. A container, or
  a VM started before spawnah did this, is put back by the next `up` or
  `refresh`.
- So a card taken off with `ip link set TAP nomaster` does not stay off. To
  keep a card off its network, set its tap down with `ip link set TAP down`,
  which holds until the VM's next start, or stop the VM. Moving it to another
  bridge is not enough: spawnah leaves it there, but puts it back on its own
  if that bridge is removed or drops it.
- The VM's MAC address is the same on every start, so an address can be
  reserved for it where that network's addresses come from. `status` shows
  it, and `mac` sets it. Left to spawnah it differs from host to host.

## Beside systemd-networkd

spawnah runs on a host whose own network is systemd-networkd's, and needs no
file of yours there. systemd ships a file, `80-vm-vt.network`, that would have
networkd manage every tap named `vt-*`: it takes a VM off its bridge, as the
VM starts and at each restart of networkd, and gives the tap an address and a
DHCP server. So spawnah has udev say which links are its own, and networkd
leaves those alone.

- Each project has a file of udev rules,
  `/run/udev/rules.d/81-spawnah-PROJECT.rules`. It names the project's bridges
  and the host's ends of its VMs' and containers' cards, and sets
  `ID_NET_MANAGED_BY=spawnah` on them. Taps of VMs you start with
  `systemd-vmspawn` yourself are not in it, and stay networkd's.
- A network, a container, or a VM with a card writes the file as it starts,
  before it makes its link, if the file is not there or names other links.
  `up`, `refresh`, `down`, `start`, `stop` and `restart` do too. `destroy`
  removes it, and so does a reboot.
- networkd is never asked to reload, so your own links and files are left as
  they are. Only systemd-udevd reads its rules again, which changes no link. If
  it does not answer within five seconds, the guest starts all the same and its
  journal says so.
- No `.network` file applies to spawnah's links, one of yours that matches every
  link included.
- If such a file of yours took a network before an update, the network has lost
  its address. `refresh` does not put that right. Run it, restart networkd, and
  then run `systemctl kill -s KILL spawnah-PROJECT-net-NAME`, which gives the
  address back and leaves the network's guests running.
- A VM on any network that is on no bridge is put back within a few seconds, as
  one [on a bridge of the host's](#a-network-the-host-has) is.
- After an update from a spawnah that did not do this, run `up` or `refresh`
  once. It puts guests that lost their bridge back on it, and removes the
  addresses networkd gave their taps. No guest restarts for it. networkd also
  turned on IPv6 forwarding for the whole host, which stays on until a reboot or
  `sysctl net.ipv6.conf.all.forwarding=0`. Leave it on if the host routes IPv6
  for something else.

## Several network cards

A VM has a network card on each network in `networks`, in the order given,
and one more on `bridge` if it names one:

```toml
[vm.db]
image    = "quay.io/fedora/fedora-bootc:45"
networks = ["lan", "storage"]
bridge   = "br0"
ip       = "10.50.0.20"   # on lan, the first
```

- `mac` and `ip` are the first card's. Each other card has a MAC address
  derived from the names, the same on every start, and takes an address
  from its network's pool. `status` shows the first card's address.
- Each card has a PCI address of its own, in the order above: see
  [Several network cards](#several-network-cards).
- Each network with a way out gives the guest a default route, so a VM on
  two `nat` networks has two. Give the second `default_route = false` to
  keep one.
- Adding or taking away a card restarts the VM.

For more than one of the host's bridges, a card on a bridge before one on a
network, or an address on every card, list the cards instead:

```toml
[[vm.db.cards]]
bridge = "br0"
mac    = "52:54:00:65:86:61"

[[vm.db.cards]]
bridge = "br0.22"

[[vm.db.cards]]
network = "lan"
mac     = "52:54:00:65:86:62"
ip      = "10.50.0.20"
```

- Each card is on a `network` of the spec's or a `bridge` of the host's. Up
  to 20, 16 of them on networks.
- Each card has a fixed PCI address, whatever the systemd version: the
  first at `00:0c.0`, then `.1` and on, eight to a device, then `00:0d.0`
  and `00:0e.0`. With systemd's usual names a guest calls them `enp0s12f0`,
  `enp0s12f1` and on, a card keeping its name as others are added after it.
  Matching by MAC still holds if the image names them another way. A VM with cards made
  before spawnah placed them is restarted once by the next `up`, and its
  cards' names change then.
- `mac` and, on a network, `ip` are that card's. A card with no `mac` has
  one derived from the names, as above, so `networks` and `bridge` moved to
  cards keep their addresses and the VM is not restarted.
- `cards` is in place of `networks`, `bridge`, `mac` and `ip`.
- `status` shows the first card on a network; `inspect` shows every card,
  with its tap and the bridge it is on.
