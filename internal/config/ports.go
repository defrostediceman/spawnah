// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Port is a port of the host's published for a guest.
type Port struct {
	// Addr is the address of the host's it is on; unset for all of them.
	Addr        netip.Addr
	Host, Guest uint16
	UDP         bool
}

// MaxPorts bounds the ports of a network's guests taken together: each has
// rules, which the network puts in all at once and looks at every second. It
// is tested with this many.
const MaxPorts = 128

const portForm = `want "HOSTPORT:PORT", with an address of the host's and ":" before it, or "/udp" after it, if need be`

// ParsePort reads a port as ports has it: [ADDRESS:]HOSTPORT:PORT[/tcp|/udp].
func ParsePort(s string) (Port, error) {
	var p Port
	if strings.ContainsAny(s, "[]") || strings.Count(s, ":") > 2 {
		return p, fmt.Errorf("%q: only IPv4 is supported", s)
	}
	rest, proto, found := strings.Cut(s, "/")
	if found && proto != "tcp" && proto != "udp" {
		return p, fmt.Errorf("%q: %q: want tcp or udp", s, proto)
	}
	p.UDP = proto == "udp"
	parts := strings.Split(rest, ":")
	if len(parts) == 3 {
		addr, err := netip.ParseAddr(parts[0])
		switch {
		case err != nil || !addr.Is4():
			return p, fmt.Errorf("%q: %q is not an IPv4 address", s, parts[0])
		case addr.IsLoopback():
			return p, fmt.Errorf("%q: a port is not published on the host's loopback addresses: a guest could not answer", s)
		case addr.IsMulticast() || addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
			return p, fmt.Errorf("%q: %s is not an address of a host's", s, addr)
		case !addr.IsUnspecified():
			p.Addr = addr
		}
		parts = parts[1:]
	}
	if len(parts) != 2 {
		return p, fmt.Errorf("%q: %s", s, portForm)
	}
	for i, to := range []*uint16{&p.Host, &p.Guest} {
		n, err := strconv.ParseUint(parts[i], 10, 16)
		switch {
		case strings.Contains(parts[i], "-"):
			return p, fmt.Errorf("%q: ranges are not supported; give each port", s)
		case err != nil || n == 0 || parts[i][0] == '0' || parts[i][0] == '+':
			return p, fmt.Errorf("%q: %q is not a port, from 1 to 65535", s, parts[i])
		}
		*to = uint16(n)
	}
	return p, nil
}

// String is the port as ParsePort reads it, always written the same.
func (p Port) String() string {
	s := fmt.Sprintf("%d:%d", p.Host, p.Guest)
	if p.Addr.IsValid() {
		s = p.Addr.String() + ":" + s
	}
	if p.UDP {
		s += "/udp"
	}
	return s
}

// OnHost names the port of the host's, such as 192.0.2.1:53/udp.
func (p Port) OnHost() string {
	proto := "tcp"
	if p.UDP {
		proto = "udp"
	}
	if p.Addr.IsValid() {
		return fmt.Sprintf("%s:%d/%s", p.Addr, p.Host, proto)
	}
	return fmt.Sprintf("%d/%s", p.Host, proto)
}

// Overlaps reports whether some connection to the host would be to both.
func (p Port) Overlaps(o Port) bool {
	return p.Host == o.Host && p.UDP == o.UDP && (!p.Addr.IsValid() || !o.Addr.IsValid() || p.Addr == o.Addr)
}

// Covers reports whether every connection to o is to p too.
func (p Port) Covers(o Port) bool {
	return p.Overlaps(o) && (!p.Addr.IsValid() || p.Addr == o.Addr)
}

// checkPorts writes a guest's ports the one way, in order, as their order
// means nothing. network is that of the address they go to, "" for none.
func checkPorts(ports []string, network string, nets map[string]Network) ([]string, []error) {
	if len(ports) == 0 {
		return nil, nil
	}
	var errs []error
	n := nets[network]
	reached, other := map[string]string{
		ModeRouted:   "the outside reaches this one's at their own addresses",
		ModeIsolated: "nothing but the host reaches this one's",
		ModeSwitch:   "nothing but each other reaches this one's",
	}[n.Mode]
	switch {
	case network == "":
		errs = append(errs, errors.New("ports: there is no ip on a nat network for them to go to; set ip"))
	case other:
		errs = append(errs, fmt.Errorf("ports: network %s is %s: only a nat network's guests have ports published; %s", network, n.Mode, reached))
	case n.DefaultRoute != nil && !*n.DefaultRoute:
		errs = append(errs, fmt.Errorf("ports: network %s has default_route = false, so the guest's answers would not come back this way", network))
	}
	var parsed []Port
	for _, s := range ports {
		p, err := ParsePort(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("ports: %w", err))
			continue
		}
		parsed = append(parsed, p)
	}
	out := make([]string, 0, len(parsed))
	for _, p := range parsed {
		out = append(out, p.String())
	}
	slices.Sort(out)
	return out, errs
}

// portNetwork is the network of the address a VM's ports go to: its first
// card's that has an ip.
func (v *VM) portNetwork() string {
	for _, c := range v.NetCards() {
		if c.IP != "" {
			return c.Network
		}
	}
	return ""
}

// portNetwork is the network of the address a container's ports go to.
func (ct *Container) portNetwork() string {
	if ct.IP == "" || len(ct.Networks) == 0 {
		return ""
	}
	return ct.Networks[0]
}

// tooManyPorts reports the networks whose guests have more than MaxPorts.
func tooManyPorts(vms map[string]VM, cts map[string]Container) []error {
	count := map[string]int{}
	for _, v := range vms {
		count[v.portNetwork()] += len(v.Ports)
	}
	for _, ct := range cts {
		count[ct.portNetwork()] += len(ct.Ports)
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(count)) {
		if n := count[name]; name != "" && n > MaxPorts {
			errs = append(errs, fmt.Errorf("network.%s: its guests have %d ports published; at most %d on one network: put some of the guests on another", name, n, MaxPorts))
		}
	}
	return errs
}

// portClashes reports a port of the host's published twice.
func portClashes(vms map[string]VM, cts map[string]Container) []error {
	type claim struct {
		who  string
		port Port
	}
	var claims []claim
	add := func(who string, ports []string) {
		for _, s := range ports {
			if p, err := ParsePort(s); err == nil {
				claims = append(claims, claim{who, p})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(vms)) {
		add("vm."+name, vms[name].Ports)
	}
	for _, name := range slices.Sorted(maps.Keys(cts)) {
		add("container."+name, cts[name].Ports)
	}
	var errs []error
	for i, c := range claims {
		for _, o := range claims[:i] {
			switch {
			case !c.port.Overlaps(o.port):
				continue
			case c.who == o.who:
				errs = append(errs, fmt.Errorf("%s: ports: %s on the host is there twice", c.who, c.port.OnHost()))
			default:
				errs = append(errs, fmt.Errorf("%s: ports: %s on the host is also %s's", c.who, c.port.OnHost(), o.who))
			}
			break
		}
	}
	return errs
}
