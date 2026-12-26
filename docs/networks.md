# Networks

spawnah serves DHCP on a packet socket, so a host firewall cannot block it.

- On a `nat` network guests can open connections to the outside and to the
  host. Nothing outside can open one to a guest, but by a
  [published port](#published-ports).
- On a `routed` network the host forwards between the guests and the outside
  in both directions and changes no address. The outside needs a route to
  the subnet by way of the host, or a guest's packets leave and nothing
  comes back. Guests are still held to their own addresses, as below, and
  nothing of spawnah's stands between the outside and them: what may reach
  the guests is the host's own firewall's to say.
- On an `isolated` network guests reach each other and get addresses, and
  nothing else: not the outside, and not the host. The host can still open
  connections to them, so SSH from the host works.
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
  `nat` or `routed` network each still reaches the host and the outside. On an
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
  By a port that is only taken away they still go to the guest, for as long as
  the sender does not pause.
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
  restarted in NetworkManager, with `nmcli con up` alone too. A VM started
  before spawnah did this stays cut off until it is restarted, and so does a
  container on a bridge of the host's.
- So a card taken off with `ip link set TAP nomaster` does not stay off. To
  keep a card off its network, set its tap down with `ip link set TAP down`,
  which holds until the VM's next start, or stop the VM. Moving it to another
  bridge is not enough: spawnah leaves it there, but puts it back on its own
  if that bridge is removed or drops it.
- The VM's MAC address is the same on every start, so an address can be
  reserved for it where that network's addresses come from. `status` shows
  it, and `mac` sets it. Left to spawnah it differs from host to host.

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
