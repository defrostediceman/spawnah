// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// Listener is a port that a program on the host listens on.
type Listener struct {
	Addr netip.Addr
	Port uint16
	UDP  bool
}

// ports finds the ports that another installed guest has published, or that a
// program on the host listens on: the guest would take its connections. One
// the guest has published already, and has now, takes nothing more from the
// host and is not looked for on it again.
func (c *checks) ports(ctx context.Context, actions []plan.Action) {
	c.id = ""
	wanted := false
	mine := map[string]bool{}
	for _, act := range actions {
		if act.Desired != nil {
			ports, _, _ := act.Desired.Published()
			wanted = wanted || len(ports) > 0
			mine[act.Desired.Project+"/"+act.ID()] = true
		} else {
			mine[act.Existing.Project+"/"+act.ID()] = true
		}
	}
	if !wanted {
		return
	}
	installed, err := host.DiscoverGuests(filepath.Dir(unit.Path("", "", "", c.a.Unit)))
	if err != nil {
		c.add("whether another guest has the ports to publish", err)
		return
	}
	var listening []Listener
	if c.a.Listening != nil {
		if listening, err = c.a.Listening(); err != nil {
			c.add("whether a program listens on the ports to publish", fmt.Errorf("looking for programs on the ports to publish: %w", err))
		}
	}
	leaving := leavingHostNetwork(actions)
	for _, act := range actions {
		if act.Desired == nil {
			continue
		}
		c.id = act.ID()
		ports, _, _ := act.Desired.Published()
		for _, s := range ports {
			p, err := config.ParsePort(s)
			if err != nil {
				c.add("ports", fmt.Errorf("ports: %w", err))
				continue
			}
			c.port(ctx, act.Desired, p, installed, mine, listening, leaving)
		}
	}
}

func (c *checks) port(ctx context.Context, r *resource.Resource, p config.Port, installed []host.Existing, mine map[string]bool, listening []Listener, leaving []string) {
	what := fmt.Sprintf("whether a program on the host listens on %s", p.OnHost())
	had, unseen := false, false
	for _, x := range installed {
		for _, o := range resource.PortsIn(x.Spec) {
			other, err := config.ParsePort(o)
			if err != nil || !p.Overlaps(other) {
				continue
			}
			if x.Project == r.Project && x.ID() == r.ID() && other.Covers(p) {
				// Only root can read the rules that say so.
				unseen = c.a.Unprivileged
				had = had || !unseen && c.a.publishes(ctx, x, o)
			}
			if !mine[x.Project+"/"+x.ID()] {
				c.add(what, hint.New(fmt.Sprintf("ports: %s on the host is published for %s of project %s", p.OnHost(), x.ID(), x.Project),
					"publish another port, or take it from the other first"))
				return
			}
		}
	}
	if had || !slices.ContainsFunc(listening, func(l Listener) bool {
		return p.Overlaps(config.Port{Addr: l.Addr, Host: l.Port, UDP: l.UDP})
	}) {
		return
	}
	if unseen {
		c.skip(fmt.Sprintf("whether %s on the host, which a program listens on, is the guest's already", p.OnHost()))
		return
	}
	msg := fmt.Sprintf("ports: a program on the host listens on %s, and the guest would take its connections", p.OnHost())
	const see = "publish another port, or on an address the program does not listen on; see which it is with: ss -lntup"
	if len(leaving) > 0 {
		c.add(what, hint.New(msg, "a container that these changes take off the host's network may be what listens: stop it first with: systemctl stop %s; if it is another program, "+see,
			strings.Join(leaving, " ")))
		return
	}
	c.add(what, hint.New(msg, see))
}

// publishes reports whether the network of a guest that is installed publishes
// its port now: not if it is down.
func (a *Applier) publishes(ctx context.Context, x host.Existing, port string) bool {
	if a.Published == nil {
		return false
	}
	r := resource.Resource{Kind: x.Kind}
	var err error
	if x.Kind == resource.KindContainer {
		err = json.Unmarshal([]byte(x.Spec), &r.Container)
	} else {
		err = json.Unmarshal([]byte(x.Spec), &r.VM)
	}
	_, network, ip := r.Published()
	if err != nil || network == "" {
		return false
	}
	// With its time already up, it looks once and waits for nothing.
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return a.Published(ctx, x.Project, network, map[string][]string{ip: {port}}) == nil
}

// leavingHostNetwork is the units of the running containers on the host's
// network that the actions remove or give a network of their own: until then
// what they listen on is the host's.
func leavingHostNetwork(actions []plan.Action) []string {
	var out []string
	for _, act := range actions {
		if act.Kind() != resource.KindContainer || act.Existing == nil || !act.Existing.Active ||
			act.Desired != nil && !act.Desired.Container.OwnNetwork() {
			continue
		}
		var was resource.Container
		if json.Unmarshal([]byte(act.Existing.Spec), &was) == nil && !was.OwnNetwork() {
			out = append(out, act.Existing.UnitName())
		}
	}
	return out
}

// Listening returns the ports programs on this host listen on, but for those
// on its loopback addresses, which a published port leaves alone.
func Listening() ([]Listener, error) { return listening("/proc/net") }

func listening(dir string) ([]Listener, error) {
	var out []Listener
	for _, table := range []struct {
		file, state string
		udp         bool
	}{{"tcp", "0A", false}, {"tcp6", "0A", false}, {"udp", "07", true}, {"udp6", "07", true}} {
		f, err := os.Open(filepath.Join(dir, table.file)) //nolint:gosec // a table of the kernel's
		if errors.Is(err, os.ErrNotExist) {
			continue // no IPv6
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			// sl local_address rem_address st ...
			fields := strings.Fields(sc.Text())
			if len(fields) < 4 || fields[3] != table.state {
				continue
			}
			addr, port, ok := socketAddr(fields[1])
			// An IPv6 address of one interface's takes no IPv4 connections.
			if !ok || addr.IsLoopback() || (addr.Is6() && !addr.IsUnspecified()) {
				continue
			}
			l := Listener{Port: port, UDP: table.udp}
			if !addr.IsUnspecified() {
				l.Addr = addr
			}
			out = append(out, l)
		}
		err = sc.Err()
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// socketAddr reads an address as /proc/net has it: 32-bit words in the
// host's byte order, which is little-endian on all spawnah runs on.
func socketAddr(s string) (netip.Addr, uint16, bool) {
	ip, port, ok := strings.Cut(s, ":")
	b, err := hex.DecodeString(ip)
	n, perr := strconv.ParseUint(port, 16, 16)
	if !ok || err != nil || perr != nil || len(b)%4 != 0 {
		return netip.Addr{}, 0, false
	}
	for i := 0; i < len(b); i += 4 {
		slices.Reverse(b[i : i+4])
	}
	addr, ok := netip.AddrFromSlice(b)
	return addr.Unmap(), uint16(n), ok
}

// publish records a guest's new ports in its unit, where its network's daemon
// finds them. The unit is otherwise left as it is, and what runs too.
func (a *Applier) publish(ctx context.Context, r resource.Resource) error {
	path := unit.Path(r.Project, r.Kind, r.Name, a.Unit)
	was, err := os.ReadFile(path) //nolint:gosec // the guest's own unit
	if err != nil {
		return err
	}
	now, err := unit.Respec(string(was), r.SpecJSON())
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	// Nothing systemd reads has changed, but it would say the file has.
	return a.rewrite(ctx, path, string(was), now)
}

// retext writes a unit again if this version writes it otherwise: see
// unit.Retext. systemd takes that up as it reloads: the network, and what is on
// it, or the VM runs on.
func (a *Applier) retext(ctx context.Context, r resource.Resource) error {
	path := unit.Path(r.Project, r.Kind, r.Name, a.Unit)
	was, err := os.ReadFile(path) //nolint:gosec // the resource's own unit
	if err != nil {
		return err
	}
	now, dated := unit.Retext(string(was), r)
	if !dated {
		return nil
	}
	return a.rewrite(ctx, path, string(was), now)
}

// rewrite puts now in place of a unit that goes on running, and was back if
// systemd does not take it up, so that the next plan finds it still to do.
func (a *Applier) rewrite(ctx context.Context, path, was, now string) error {
	if err := writeFile(path, now, 0o644); err != nil {
		return err
	}
	if err := a.Systemd.DaemonReload(ctx); err != nil {
		return errors.Join(err, writeFile(path, was, 0o644))
	}
	return nil
}

// awaitPorts says so if a network does not publish the ports of the guests
// that were changed: its daemon may be one from before it knew of ports.
func (a *Applier) awaitPorts(ctx context.Context, actions []plan.Action, failed []string) {
	if a.Published == nil {
		return
	}
	wanted := map[string]map[string][]string{}
	project := ""
	for _, act := range actions {
		if act.Desired == nil || act.UnitOnly || slices.Contains(failed, act.ID()) {
			continue
		}
		if ports, network, ip := act.Desired.Published(); len(ports) > 0 {
			if wanted[network] == nil {
				wanted[network] = map[string][]string{}
			}
			wanted[network][ip] = ports
			project = act.Desired.Project
		}
	}
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		if err := a.Published(ctx, project, name, wanted[name]); err != nil {
			a.Logf("network.%s: %v", name, err)
			if h := hint.Of(err); h != "" {
				a.Logf("hint: %s", h)
			}
		}
	}
}
