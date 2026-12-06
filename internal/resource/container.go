// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"math"

	"github.com/defrostediceman/spawnah/internal/config"
)

// ctSchema is mixed into every container's Hash, as vmSchema is into VMs'.
const ctSchema = "3"

// Container is a program run under systemd-nspawn from a root directory on
// the host. See config.Container for each setting.
type Container struct {
	Machine      string            `json:"machine"`
	Root         string            `json:"root"`
	Command      []string          `json:"command"`
	Env          map[string]string `json:"env,omitempty"`
	Workdir      string            `json:"workdir,omitempty"`
	User         string            `json:"user,omitempty"`
	Binds        []string          `json:"binds,omitempty"`
	Credentials  map[string]string `json:"credentials,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Memory       uint64            `json:"memory,omitempty"`
	// CPUQuota is the CPU time it may use, in percent of one CPU.
	CPUQuota int `json:"cpu_quota,omitempty"`
	// Restart is "on-failure" or "never"; empty for always.
	Restart   string   `json:"restart,omitempty"`
	Manual    bool     `json:"manual,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`
	// After is the units of DependsOn; hashed, so that a name that changes
	// kind rewrites the unit.
	After []string `json:"after,omitempty"`
	// NICs are its interfaces on the spec's networks, the first first. Each
	// is a veth whose host end, Tap, is a port of the network's bridge.
	NICs []NIC `json:"nics,omitempty"`
	// IP is the address reserved for the first interface.
	IP string `json:"ip,omitempty"`
	// Isolated is set for one with a network of its own and no way out from
	// it, which is given no DNS servers: it could reach none.
	Isolated bool `json:"isolated,omitempty"`
	// HostLink is its interface on a network of the host's, if it has one.
	HostLink *HostLink `json:"host_link,omitempty"`
}

// HostLink is a container's interface on a network of the host's: a veth on
// the host's bridge, a macvlan or an ipvlan on the host's NIC, or the NIC.
type HostLink struct {
	// Kind is "bridge", "macvlan", "ipvlan" or "interface".
	Kind string `json:"kind"`
	// Parent is the host's bridge or NIC.
	Parent string `json:"parent"`
	// Tap is a veth's host end.
	Tap     string `json:"tap,omitempty"`
	MAC     string `json:"mac,omitempty"`
	Address string `json:"address"`
	Gateway string `json:"gateway,omitempty"`
}

// OwnNetwork reports whether it has a network namespace of its own.
func (ct *Container) OwnNetwork() bool { return len(ct.NICs) > 0 || ct.HostLink != nil }

// Netns is the network namespace of a container with interfaces of its own,
// made before it starts and named so that nspawn can be given it.
func (ct *Container) Netns() string { return "spawnah-" + ct.Machine }

func containerResource(c *config.Config, name string, ct config.Container) Resource {
	spec := &Container{
		Machine:      MachineName(c.Project, name),
		Root:         ct.Root,
		Command:      ct.Command,
		Env:          ct.Env,
		Workdir:      ct.Workdir,
		User:         ct.User,
		Binds:        ct.Binds,
		Credentials:  ct.Credentials,
		Capabilities: ct.Capabilities,
		Memory:       uint64(ct.Memory),
		CPUQuota:     int(math.Round(ct.CPUs * 100)),
		Restart:      ct.Restart,
		Manual:       !ct.Starts(),
		DependsOn:    ct.DependsOn,
		After:        afterUnits(c, ct.DependsOn),
		IP:           ct.IP,
	}
	if kind, parent := ct.HostLink(); kind != "" {
		spec.HostLink = &HostLink{Kind: kind, Parent: parent, MAC: ct.HostMAC, Address: ct.Address, Gateway: ct.Gateway}
		if kind == "bridge" {
			spec.HostLink.Tap = ExtraTap(c.Project, name, "container bridge "+parent)
		}
	}
	// No way out: no network with one, and no gateway on the host's.
	spec.Isolated = (len(ct.Networks) > 0 || spec.HostLink != nil) && ct.Gateway == ""
	for _, n := range ct.Networks {
		if c.Networks[n].Mode != config.ModeIsolated {
			spec.Isolated = false
		}
	}
	for i, n := range ct.Networks {
		mac := ct.MAC
		if i > 0 {
			mac = ct.ExtraMACs[i-1]
		}
		spec.NICs = append(spec.NICs, NIC{Network: n, Bridge: BridgeName(c.Project, n), MAC: mac,
			Tap: ExtraTap(c.Project, name, "container network "+n)})
	}
	return Resource{
		Project: c.Project, Kind: KindContainer, Name: name,
		Hash: hash(ctSchema, spec), Container: spec,
	}
}
