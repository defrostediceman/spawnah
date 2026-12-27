// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Container is a program run under systemd-nspawn from an OCI image, as podman
// would run it.
type Container struct {
	// Image is the image it runs, such as docker.io/library/caddy:2.
	Image string `toml:"image"`
	// Entrypoint replaces the image's.
	Entrypoint []string `toml:"entrypoint"`
	// Command replaces the image's command: the arguments after the
	// entrypoint, or with none the program and its arguments.
	Command []string `toml:"command"`
	// Env is added to the image's environment, a name in both taking this
	// value.
	Env map[string]string `toml:"env"`
	// EnvFiles maps a variable's name to a host file read at each start, whose
	// content is its value.
	EnvFiles map[string]string `toml:"env_files"`
	// Workdir is the directory, inside the container, it starts in, in place
	// of the image's.
	Workdir string `toml:"workdir"`
	// User is the user, inside the container, it runs as, in place of the
	// image's.
	User string `toml:"user"`
	// Binds are host paths mounted in the container, each
	// "HOST:CONTAINER" or "HOST:CONTAINER:ro".
	Binds []string `toml:"binds"`
	// Credentials maps a credential's name to a host file read at each start,
	// for $CREDENTIALS_DIRECTORY.
	Credentials map[string]string `toml:"credentials"`
	// Capabilities are added to the ones nspawn gives a container.
	Capabilities []string `toml:"capabilities"`
	// Memory is the most the container may use; unset is no limit.
	Memory Size `toml:"memory"`
	// CPUs is how many CPUs' time it may use, such as 0.5; unset is no
	// limit.
	CPUs float64 `toml:"cpus"`
	// Restart is when systemd starts it again after it stops by itself:
	// always (the default for a container), on-failure or never.
	Restart   string            `toml:"restart"`
	Autostart *bool             `toml:"autostart"`
	DependsOn []string          `toml:"depends_on"`
	Labels    map[string]string `toml:"labels"`
	// Networks are the spec's networks the container is on, an interface on
	// each, in the order given.
	Networks []string `toml:"networks"`
	// MAC is the first interface's address; derived from the names if unset.
	MAC string `toml:"mac"`
	// ExtraMACs are the other interfaces' addresses, derived by Load.
	ExtraMACs []string `toml:"-"`
	// IP is an address reserved for it on the first network.
	IP string `toml:"ip"`
	// Ports are ports of the host's whose connections go to it at that
	// address, as a VM's are.
	Ports []string `toml:"ports"`

	// At most one of these gives it an interface on a network of the host's,
	// with Address on it.
	Bridge    string `toml:"bridge"`
	Macvlan   string `toml:"macvlan"`
	Ipvlan    string `toml:"ipvlan"`
	Interface string `toml:"interface"`
	// Address is that interface's, with its prefix length, such as
	// 192.168.1.50/24, or AddressDHCP.
	Address string `toml:"address"`
	// Gateway is the default route through that network, preferred to the
	// spec's networks'. A lease brings its own.
	Gateway string `toml:"gateway"`
	// HostMAC is the address derived for a veth's or a macvlan's end.
	HostMAC string `toml:"-"`
}

// AddressDHCP has the host's network's DHCP server give the address.
const AddressDHCP = "dhcp"

// HostLink is the kind of host-network interface ("bridge", "macvlan",
// "ipvlan", "interface" or "") and its parent.
func (ct *Container) HostLink() (kind, parent string) {
	for _, l := range []struct{ kind, parent string }{
		{"bridge", ct.Bridge}, {"macvlan", ct.Macvlan}, {"ipvlan", ct.Ipvlan}, {"interface", ct.Interface},
	} {
		if l.parent != "" {
			return l.kind, l.parent
		}
	}
	return "", ""
}

var (
	userRe = regexp.MustCompile(`^([a-z_][a-z0-9_-]{0,31}|[0-9]{1,10})$`)
)

// Starts reports whether the container is started at boot and by `up`.
func (ct *Container) Starts() bool { return ct.Autostart == nil || *ct.Autostart }

// Matches reports whether the container has every one of the labels.
func (ct *Container) Matches(selector []string) bool { return matches(ct.Labels, selector) }

// plainPath reports whether p is an absolute path that goes on a command
// line as it is, and in a bind's HOST:CONTAINER form.
func plainPath(p string) bool {
	return path.IsAbs(p) && p == path.Clean(p) &&
		!strings.ContainsFunc(p, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\%$:,`, r) })
}

// printable reports whether s has nothing a unit file could take for
// something else: no control character and no newline.
func printable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f })
}

func (ct *Container) validate(nets map[string]Network, b base) []error {
	errs := checkNetworks(ct.Networks, nets)
	errs = append(errs, ct.validateHostLink(nets)...)
	if ct.MAC != "" {
		mac, err := checkMAC(ct.MAC)
		switch {
		case err != nil:
			errs = append(errs, err)
		case len(ct.Networks) == 0:
			errs = append(errs, errors.New("mac: the container is on none of the spec's networks"))
		}
		ct.MAC = mac
	}
	if ct.IP != "" {
		first := ""
		if len(ct.Networks) > 0 {
			first = ct.Networks[0]
		}
		ip, err := checkIP(ct.IP, first, nets)
		switch {
		case err != nil:
			errs = append(errs, err)
		case first == "":
			errs = append(errs, errors.New("ip: the container is on none of the spec's networks"))
		}
		ct.IP = ip
	}
	ports, perrs := checkPorts(ct.Ports, ct.portNetwork(), nets)
	ct.Ports, errs = ports, append(errs, perrs...)
	if len(ct.Ports) > 0 && (ct.Gateway != "" || ct.Address == AddressDHCP) {
		errs = append(errs, errors.New(`ports: with gateway, or address "dhcp", its answers leave by the host's network, not the way the connection came`))
	}
	switch {
	case ct.Image == "":
		errs = append(errs, errors.New("image is required: the image it runs, such as docker.io/library/caddy:2"))
	case strings.ContainsAny(ct.Image, " \t\n"):
		errs = append(errs, fmt.Errorf("image %q: contains whitespace", ct.Image))
	case strings.HasPrefix(ct.Image, "-"):
		errs = append(errs, fmt.Errorf("image %q: is not an image reference", ct.Image))
	}
	for _, l := range []struct {
		key  string
		args []string
	}{{"entrypoint", ct.Entrypoint}, {"command", ct.Command}} {
		if l.args != nil && len(l.args) == 0 && l.key == "entrypoint" {
			errs = append(errs, errors.New("entrypoint: leave it out for the image's, or name a program"))
		}
		for i, arg := range l.args {
			if !printable(arg) || i == 0 && arg == "" {
				errs = append(errs, fmt.Errorf("%s: %q has a control character, or is an empty program", l.key, arg))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ct.Env)) {
		if !envRe.MatchString(name) || !printable(ct.Env[name]) {
			errs = append(errs, fmt.Errorf("env.%s: a name of letters, digits and \"_\", and a value with no control characters", name))
		}
	}
	errs = append(errs, ct.resolveEnvFiles(b)...)
	if ct.Workdir != "" && !plainPath(ct.Workdir) {
		errs = append(errs, fmt.Errorf("workdir %q: a full path inside the container", ct.Workdir))
	}
	if ct.User != "" && !userRe.MatchString(ct.User) {
		errs = append(errs, fmt.Errorf("user %q: a user name or number", ct.User))
	}
	var targets []string
	for i, bind := range ct.Binds {
		parts := strings.Split(bind, ":")
		if len(parts) == 3 && parts[2] == "ro" {
			parts = parts[:2]
		} else if len(parts) != 2 {
			errs = append(errs, fmt.Errorf(`binds: %q: want "HOST:CONTAINER" or "HOST:CONTAINER:ro"`, bind))
			continue
		}
		host, err := b.path(parts[0])
		if err != nil || !plainPath(host) || !plainPath(parts[1]) {
			errs = append(errs, fmt.Errorf("binds: %q: both paths in plain characters with no spaces, quotes or colons, the second a full path", bind))
			continue
		}
		if parts[1] == "/" || slices.ContainsFunc([]string{"/proc", "/sys", "/dev"}, func(d string) bool {
			return parts[1] == d || strings.HasPrefix(parts[1], d+"/")
		}) {
			errs = append(errs, fmt.Errorf("binds: %q: not onto /, /proc, /sys or /dev, which nspawn sets up itself", bind))
			continue
		}
		if slices.Contains(targets, parts[1]) {
			errs = append(errs, fmt.Errorf("binds: %s is mounted on twice", parts[1]))
		}
		targets = append(targets, parts[1])
		ct.Binds[i] = host + ":" + strings.Join(parts[1:], ":")
		if strings.HasSuffix(bind, ":ro") {
			ct.Binds[i] += ":ro"
		}
	}
	for name, entry := range ct.Credentials {
		p, err := resolveCredential(name, entry, b.path, b)
		if err != nil {
			errs = append(errs, fmt.Errorf("credentials: %w", err))
			continue
		}
		ct.Credentials[name] = p
	}
	for _, c := range ct.Capabilities {
		if !ValidCapability(c) {
			errs = append(errs, fmt.Errorf("capabilities: %q: not a capability's name, such as CAP_NET_RAW (see capabilities(7))", c))
		}
	}
	if ct.Memory != 0 && ct.Memory < 16*MiB {
		errs = append(errs, fmt.Errorf("memory %s: at least 16M", ct.Memory))
	}
	if ct.CPUs < 0 || ct.CPUs > 1024 || ct.CPUs != 0 && ct.CPUs < 0.01 {
		errs = append(errs, fmt.Errorf("cpus %v: from 0.01 up", ct.CPUs))
	}
	switch ct.Restart {
	case "", "always":
		ct.Restart = ""
	case "on-failure", "never":
	default:
		errs = append(errs, fmt.Errorf("restart %q: want always, on-failure or never", ct.Restart))
	}
	return append(errs, labelErrors(ct.Labels)...)
}

func (ct *Container) resolveEnvFiles(b base) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(ct.EnvFiles)) {
		fail := func(why string) { errs = append(errs, fmt.Errorf("env_files.%s: %s", name, why)) }
		_, env := ct.Env[name]
		_, cred := ct.Credentials[name]
		switch {
		case !envRe.MatchString(name):
			fail("a name of letters, digits and \"_\"")
			continue
		case nspawnReads(name):
			fail("systemd-nspawn, which is given the variable to pass on, reads one of that name itself")
			continue
		case env:
			fail("is in env too")
			continue
		case cred:
			// Each is a credential of the unit's, under its name.
			fail("is the name of one of its credentials too")
			continue
		}
		p, err := resolveCredential(name, ct.EnvFiles[name], b.path, b)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("env_files: %w", err))
			continue
		case strings.ContainsAny(p, " \t%\\"):
			// It goes into a unit setting of its own, where nothing quotes it.
			fail(fmt.Sprintf(`%q: the path must not contain a space, a backslash or "%%"`, p))
			continue
		}
		ct.EnvFiles[name] = p
	}
	return errs
}

// nspawnReads reports whether nspawn, or what it is built on, acts on an
// environment variable of that name in its own environment.
func nspawnReads(name string) bool {
	return slices.Contains([]string{"PATH", "NOTIFY_SOCKET", "CREDENTIALS_DIRECTORY", "GCONV_PATH", "GLIBC_TUNABLES", "OPENSSL_CONF"}, name) ||
		slices.ContainsFunc([]string{"LD_", "SYSTEMD_", "LISTEN_", "WATCHDOG_", "DBUS_", "MALLOC_"}, func(p string) bool { return strings.HasPrefix(name, p) })
}

func (ct *Container) validateHostLink(nets map[string]Network) []error {
	var errs []error
	set := 0
	for _, l := range []struct{ key, name string }{
		{"bridge", ct.Bridge}, {"macvlan", ct.Macvlan}, {"ipvlan", ct.Ipvlan}, {"interface", ct.Interface},
	} {
		if l.name == "" {
			continue
		}
		set++
		switch {
		case !bridgeRe.MatchString(l.name) || l.name == "lo":
			errs = append(errs, fmt.Errorf("%s %q: not an interface name", l.key, l.name))
		case strings.HasPrefix(l.name, "sp-"), strings.HasPrefix(l.name, "vt-"):
			errs = append(errs, fmt.Errorf(`%s %q: names starting "sp-" or "vt-" are spawnah's own; use networks for one of this spec's`, l.key, l.name))
		}
	}
	if set > 1 {
		errs = append(errs, errors.New("bridge, macvlan, ipvlan and interface: at most one of them"))
	}
	// The spec's networks' interfaces are eth0, eth1 and so on, and a NIC
	// moved in keeps its name.
	if n, ok := strings.CutPrefix(ct.Interface, "eth"); ok {
		if i, err := strconv.Atoi(n); err == nil && i < len(ct.Networks) {
			errs = append(errs, fmt.Errorf("interface %q: is the name of the container's interface on network %s", ct.Interface, ct.Networks[i]))
		}
	}
	var prefix netip.Prefix
	switch {
	case ct.Address == "" && set > 0:
		errs = append(errs, errors.New(`address is required with bridge, macvlan, ipvlan or interface: such as 192.168.1.50/24, or "dhcp"`))
	case ct.Address == "":
	case set == 0:
		errs = append(errs, errors.New("address: is for the interface that bridge, macvlan, ipvlan or interface gives it"))
	case ct.Address == AddressDHCP:
		// Which network it is on, and so a clash with the spec's, is known only
		// once there is a lease: see ctnet.StartDHCP.
		if ct.Gateway != "" {
			errs = append(errs, errors.New(`gateway: address "dhcp" brings its own; leave it out`))
		}
		return errs
	default:
		p, err := netip.ParsePrefix(ct.Address)
		if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 30 || p.Masked().Addr() == p.Addr() || isBroadcast(p, p.Addr()) {
			errs = append(errs, fmt.Errorf("address %q: an IPv4 address of a host and its prefix length, from /8 to /30, such as 192.168.1.50/24, or \"dhcp\"", ct.Address))
		} else {
			prefix = p
			ct.Address = p.String()
		}
		for _, name := range slices.Sorted(maps.Keys(nets)) {
			if n := nets[name]; prefix.IsValid() && n.Prefix.IsValid() && n.Prefix.Overlaps(prefix.Masked()) {
				errs = append(errs, fmt.Errorf("address %s: overlaps network %s (%s)", ct.Address, name, n.Prefix))
			}
		}
	}
	if ct.Gateway != "" {
		gw, err := netip.ParseAddr(ct.Gateway)
		switch {
		case err != nil || !gw.Is4():
			errs = append(errs, fmt.Errorf("gateway %q: not an IPv4 address", ct.Gateway))
		case set == 0:
			errs = append(errs, errors.New("gateway: is for the interface that bridge, macvlan, ipvlan or interface gives it"))
		case prefix.IsValid() && (!prefix.Contains(gw) || gw == prefix.Addr() || gw == prefix.Masked().Addr() || isBroadcast(prefix, gw)):
			errs = append(errs, fmt.Errorf("gateway %s: not another address on %s", gw, prefix.Masked()))
		default:
			ct.Gateway = gw.String()
		}
	}
	return errs
}

func isBroadcast(p netip.Prefix, ip netip.Addr) bool {
	return p.Contains(ip) && !p.Contains(ip.Next())
}

// hostLinkClashes reports a host interface taken by one container but used by
// others, and a NIC with both a macvlan and an ipvlan.
func hostLinkClashes(vms map[string]VM, cts map[string]Container) []error {
	type use struct{ who, how string }
	uses := map[string][]use{}
	for _, name := range slices.Sorted(maps.Keys(vms)) {
		v := vms[name]
		for _, card := range v.NetCards() {
			if card.Bridge != "" {
				uses[card.Bridge] = append(uses[card.Bridge], use{"vm." + name, "bridge"})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cts)) {
		ct := cts[name]
		if kind, parent := ct.HostLink(); kind != "" {
			uses[parent] = append(uses[parent], use{"container." + name, kind})
		}
	}
	var errs []error
	for _, nic := range slices.Sorted(maps.Keys(uses)) {
		list := uses[nic]
		for i, u := range list {
			for _, other := range list[:i] {
				switch {
				case u.how == "interface" || other.how == "interface":
					errs = append(errs, fmt.Errorf("%s: %s is also %s's, and interface takes it from everything else", u.who, nic, other.who))
				case u.how != other.how && (u.how == "macvlan" || u.how == "ipvlan") && (other.how == "macvlan" || other.how == "ipvlan"):
					errs = append(errs, fmt.Errorf("%s: %s has %s's %s on it, and a NIC takes macvlans or ipvlans, not both", u.who, nic, other.who, other.how))
				}
			}
		}
	}
	return errs
}

// ValidEnv reports whether name and value may be one of a container's env.
func ValidEnv(name, value string) bool { return envRe.MatchString(name) && printable(value) }

// ValidArg reports whether s may be a word of a container's entrypoint or
// command: it has no control character, a line break included.
func ValidArg(s string) bool { return printable(s) }

// ValidLabel reports whether key = value may be a label.
func ValidLabel(key, value string) bool {
	return labelKeyRe.MatchString(key) && labelValueRe.MatchString(value)
}

// ValidUser reports whether u may be a container's user: a name or a number.
func ValidUser(u string) bool { return userRe.MatchString(u) }

// ValidCapability reports whether c is the name of a capability, such as
// CAP_NET_RAW: nspawn refuses a container's start for any other.
func ValidCapability(c string) bool { return slices.Contains(capabilities, c) }

// capabilities are those of capabilities(7), as Linux 7 has them.
var capabilities = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_DAC_READ_SEARCH", "CAP_FOWNER", "CAP_FSETID",
	"CAP_KILL", "CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_LINUX_IMMUTABLE",
	"CAP_NET_BIND_SERVICE", "CAP_NET_BROADCAST", "CAP_NET_ADMIN", "CAP_NET_RAW",
	"CAP_IPC_LOCK", "CAP_IPC_OWNER", "CAP_SYS_MODULE", "CAP_SYS_RAWIO", "CAP_SYS_CHROOT",
	"CAP_SYS_PTRACE", "CAP_SYS_PACCT", "CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_NICE",
	"CAP_SYS_RESOURCE", "CAP_SYS_TIME", "CAP_SYS_TTY_CONFIG", "CAP_MKNOD", "CAP_LEASE",
	"CAP_AUDIT_WRITE", "CAP_AUDIT_CONTROL", "CAP_SETFCAP", "CAP_MAC_OVERRIDE", "CAP_MAC_ADMIN",
	"CAP_SYSLOG", "CAP_WAKE_ALARM", "CAP_BLOCK_SUSPEND", "CAP_AUDIT_READ", "CAP_PERFMON",
	"CAP_BPF", "CAP_CHECKPOINT_RESTORE",
}

// ValidBindPath reports whether p is a full path that a bind, or a
// container's workdir, may name.
func ValidBindPath(p string) bool { return plainPath(p) }
