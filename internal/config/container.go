// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"net/netip"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Container is a program run under systemd-nspawn from an OCI image, as
// podman would run it: the image's files under a layer that goes with the
// container, so that nothing it writes outlasts it but what is in a bind.
type Container struct {
	// Image is the image it runs, such as docker.io/library/caddy:2. `up`
	// pulls it with podman and unpacks it.
	Image string `toml:"image"`
	// Entrypoint replaces the image's. Set, the image's command is dropped
	// too, as podman's --entrypoint does.
	Entrypoint []string `toml:"entrypoint"`
	// Command replaces the image's command: the arguments after the
	// entrypoint, or with none the program and its arguments.
	Command []string `toml:"command"`
	// Env is added to the image's environment, a name in both taking this
	// value.
	Env map[string]string `toml:"env"`
	// Workdir is the directory, inside the container, it starts in, in place
	// of the image's.
	Workdir string `toml:"workdir"`
	// User is the user, inside the container, it runs as, in place of the
	// image's. Unset in both is root, which is an unprivileged user on the
	// host. nspawn looks any other up with the container's own getent, so
	// the image must have one.
	User string `toml:"user"`
	// Binds are host paths mounted in the container, each
	// "HOST:CONTAINER" or "HOST:CONTAINER:ro". A writable one is mounted so
	// that a file the host's user N owns is user N's in the container too:
	// nothing is chowned.
	Binds []string `toml:"binds"`
	// Credentials maps a systemd credential's name to the host file it is
	// read from at each start, for the program to read from
	// $CREDENTIALS_DIRECTORY. Load makes the paths absolute.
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
	// each, in the order given. With none it shares the host's network.
	Networks []string `toml:"networks"`
	// MAC is the first interface's address; derived from the names if unset.
	MAC string `toml:"mac"`
	// ExtraMACs are the other interfaces' addresses, derived by Load.
	ExtraMACs []string `toml:"-"`
	// IP is an address reserved for it on the first network.
	IP string `toml:"ip"`

	// At most one of these gives it an interface on a network of the
	// host's, with Address on it: a veth on the host's bridge, a macvlan or
	// an ipvlan on a NIC of the host's, or that NIC itself, taken from the
	// host while the container runs.
	Bridge    string `toml:"bridge"`
	Macvlan   string `toml:"macvlan"`
	Ipvlan    string `toml:"ipvlan"`
	Interface string `toml:"interface"`
	// Address is that interface's, with its prefix length, such as
	// 192.168.1.50/24. Nothing on such a network gives it one: it would
	// need asking again before it ran out, which nothing in the container
	// does.
	Address string `toml:"address"`
	// Gateway is the default route through that network, preferred to the
	// spec's networks'.
	Gateway string `toml:"gateway"`
	// HostMAC is the address derived for a veth's or a macvlan's end.
	HostMAC string `toml:"-"`
}

// HostLink is the kind of interface it has on a network of the host's, and
// the host's interface that is made with: "bridge", "macvlan", "ipvlan" or
// "interface", or "" for none.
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
	capRe  = regexp.MustCompile(`^CAP_[A-Z_]{2,40}$`)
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

func (ct *Container) validate(nets map[string]Network, baseDir string) []error {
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
	for _, name := range sortedKeys(ct.Env) {
		if !envRe.MatchString(name) || !printable(ct.Env[name]) {
			errs = append(errs, fmt.Errorf("env.%s: a name of letters, digits and \"_\", and a value with no control characters", name))
		}
	}
	if ct.Workdir != "" && !plainPath(ct.Workdir) {
		errs = append(errs, fmt.Errorf("workdir %q: a full path inside the container", ct.Workdir))
	}
	if ct.User != "" && !userRe.MatchString(ct.User) {
		errs = append(errs, fmt.Errorf("user %q: a user name or number", ct.User))
	}
	var targets []string
	for i, b := range ct.Binds {
		parts := strings.Split(b, ":")
		if len(parts) == 3 && parts[2] == "ro" {
			parts = parts[:2]
		} else if len(parts) != 2 {
			errs = append(errs, fmt.Errorf(`binds: %q: want "HOST:CONTAINER" or "HOST:CONTAINER:ro"`, b))
			continue
		}
		host, err := expandHome(parts[0])
		if err == nil && !filepath.IsAbs(host) {
			host = filepath.Join(baseDir, host)
		}
		if err == nil {
			host, err = filepath.Abs(host)
		}
		if err != nil || !plainPath(host) || !plainPath(parts[1]) {
			errs = append(errs, fmt.Errorf("binds: %q: both paths in plain characters with no spaces, quotes or colons, the second a full path", b))
			continue
		}
		if parts[1] == "/" || slices.ContainsFunc([]string{"/proc", "/sys", "/dev"}, func(d string) bool {
			return parts[1] == d || strings.HasPrefix(parts[1], d+"/")
		}) {
			errs = append(errs, fmt.Errorf("binds: %q: not onto /, /proc, /sys or /dev, which nspawn sets up itself", b))
			continue
		}
		if slices.Contains(targets, parts[1]) {
			errs = append(errs, fmt.Errorf("binds: %s is mounted on twice", parts[1]))
		}
		targets = append(targets, parts[1])
		ct.Binds[i] = host + ":" + strings.Join(parts[1:], ":")
		if strings.HasSuffix(b, ":ro") {
			ct.Binds[i] += ":ro"
		}
	}
	for name, entry := range ct.Credentials {
		p, err := resolveCredential(name, entry, baseDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("credentials: %w", err))
			continue
		}
		ct.Credentials[name] = p
	}
	for _, c := range ct.Capabilities {
		if !capRe.MatchString(c) {
			errs = append(errs, fmt.Errorf("capabilities: %q: a name such as CAP_NET_RAW", c))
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
		errs = append(errs, errors.New("address is required with bridge, macvlan, ipvlan or interface: such as 192.168.1.50/24"))
	case ct.Address == "":
	case set == 0:
		errs = append(errs, errors.New("address: is for the interface that bridge, macvlan, ipvlan or interface gives it"))
	default:
		p, err := netip.ParsePrefix(ct.Address)
		if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 30 || p.Masked().Addr() == p.Addr() || isBroadcast(p, p.Addr()) {
			errs = append(errs, fmt.Errorf("address %q: an IPv4 address of a host and its prefix length, from /8 to /30, such as 192.168.1.50/24", ct.Address))
		} else {
			prefix = p
			ct.Address = p.String()
		}
		for _, name := range sortedKeys(nets) {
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

// isBroadcast reports whether ip is the last address of p's network.
func isBroadcast(p netip.Prefix, ip netip.Addr) bool {
	return p.Contains(ip) && !p.Contains(ip.Next())
}

// hostLinkClashes reports a host interface that one container would take
// for itself while something else, VM or container, uses it too, and a NIC
// that would carry both a macvlan and an ipvlan, which no NIC can.
func hostLinkClashes(vms map[string]VM, cts map[string]Container) []error {
	type use struct{ who, how string }
	uses := map[string][]use{}
	for _, name := range sortedKeys(vms) {
		if b := vms[name].Bridge; b != "" {
			uses[b] = append(uses[b], use{"vm." + name, "bridge"})
		}
	}
	for _, name := range sortedKeys(cts) {
		ct := cts[name]
		if kind, parent := ct.HostLink(); kind != "" {
			uses[parent] = append(uses[parent], use{"container." + name, kind})
		}
	}
	var errs []error
	for _, nic := range sortedKeys(uses) {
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
