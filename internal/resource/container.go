// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
)

// ctSchema is mixed into every container's Hash, as vmSchema is into VMs'.
const ctSchema = "4"

// Container is a program run under systemd-nspawn from an OCI image. See
// config.Container for each setting.
type Container struct {
	Machine string `json:"machine"`
	Image   string `json:"image"`
	// Unset and empty differ: an empty command drops the image's. Either
	// is null when unset.
	Entrypoint   []string          `json:"entrypoint"`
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

	// Run is how it is run: the image's settings with the spec's over them.
	// Only `up` knows it, having unpacked the image, and it is in no hash or
	// spec: the image's digest stands for it.
	Run *Run `json:"-"`
}

// Run is what a container's unit runs.
type Run struct {
	// Root is the unpacked image.
	Root string
	Argv []string
	Env  map[string]string
	Dir  string
	User string
}

// ImageConfig is the part of an image's configuration that says how to run
// it.
type ImageConfig struct {
	Env        []string `json:"Env,omitempty"`
	Entrypoint []string `json:"Entrypoint,omitempty"`
	Cmd        []string `json:"Cmd,omitempty"`
	WorkingDir string   `json:"WorkingDir,omitempty"`
	User       string   `json:"User,omitempty"`
}

// Resolve is how the container runs from the image unpacked at root, whose
// configuration is ic: as podman would run it. The spec's entrypoint
// replaces the image's and drops its command; the spec's command replaces
// the image's; the spec's environment, directory and user go over the
// image's. Of the image's user only the name is taken, not a group.
func (ct *Container) Resolve(root string, ic ImageConfig) (*Run, error) {
	run := &Run{Root: root, Env: map[string]string{}, Dir: ic.WorkingDir, User: ic.User}
	for _, kv := range ic.Env {
		if name, value, ok := strings.Cut(kv, "="); ok && name != "" {
			run.Env[name] = value
		}
	}
	maps.Copy(run.Env, ct.Env)
	entry, cmd := ic.Entrypoint, ic.Cmd
	if ct.Entrypoint != nil {
		entry, cmd = ct.Entrypoint, nil
	}
	if ct.Command != nil {
		cmd = ct.Command
	}
	run.Argv = append(slices.Clone(entry), cmd...)
	if len(run.Argv) == 0 || run.Argv[0] == "" {
		return nil, hint.New("the image names no program to run", "give the container a command")
	}
	if ct.Workdir != "" {
		run.Dir = ct.Workdir
	}
	if ct.User != "" {
		run.User = ct.User
	}
	run.User, _, _ = strings.Cut(run.User, ":")
	if run.User == "0" {
		run.User = "root"
	}
	// What the image says goes into a unit file, where a line break would
	// end the line.
	all := append(slices.Clone(run.Argv), run.Dir, run.User)
	for name, value := range run.Env {
		all = append(all, name, value)
	}
	for _, s := range all {
		if strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return nil, fmt.Errorf("the image's configuration has a control character in %q", s)
		}
	}
	return run, nil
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
		Image:        ct.Image,
		Entrypoint:   ct.Entrypoint,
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
