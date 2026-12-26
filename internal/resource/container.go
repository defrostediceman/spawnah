// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/hint"
)

// ctSchema is mixed into every container's Hash, as vmSchema is into VMs'.
const ctSchema = "5"

// Container is a program run under systemd-nspawn from an OCI image.
type Container struct {
	Machine string `json:"machine"`
	Image   string `json:"image"`
	// Unset and empty differ: an empty command drops the image's.
	Entrypoint   []string          `json:"entrypoint"`
	Command      []string          `json:"command"`
	Env          map[string]string `json:"env,omitempty"`
	EnvFiles     map[string]string `json:"env_files,omitempty"`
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
	// NICs are its interfaces on the spec's networks, the first first.
	NICs []NIC `json:"nics,omitempty"`
	// IP is the address reserved for the first interface.
	IP string `json:"ip,omitempty"`
	// Ports are as a VM's.
	Ports []string `json:"ports,omitempty"`
	// Isolated is set for one with a network of its own and no way out from
	// it, which is given no DNS servers: it could reach none.
	Isolated bool `json:"isolated,omitempty"`
	// HostLink is its interface on a network of the host's, if it has one.
	HostLink *HostLink `json:"host_link,omitempty"`

	// Run is how it is run: the image's settings with the spec's over them.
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
// configuration is ic: as podman would run it.
func (ct *Container) Resolve(root string, ic ImageConfig) (*Run, error) {
	run := &Run{Root: root, Env: map[string]string{}, Dir: ic.WorkingDir, User: ic.User}
	for _, kv := range ic.Env {
		if name, value, ok := strings.Cut(kv, "="); ok && name != "" {
			run.Env[name] = value
		}
	}
	maps.Copy(run.Env, ct.Env)
	// Given apart, each by its name alone: see EnvValue.
	for name := range ct.EnvFiles {
		delete(run.Env, name)
	}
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
	// end the line. A tab in a value is quoted there, as the official
	// postgres images have in theirs.
	control := func(tab bool) func(rune) bool {
		return func(r rune) bool { return (r < ' ' && (!tab || r != '\t')) || r == 0x7f }
	}
	for _, s := range append(slices.Clone(run.Argv), run.Dir, run.User) {
		if strings.ContainsFunc(s, control(false)) {
			return nil, fmt.Errorf("the image's configuration has a control character in %q", s)
		}
	}
	for name, value := range run.Env {
		if strings.ContainsFunc(name, control(false)) || strings.ContainsFunc(value, control(true)) {
			return nil, fmt.Errorf("the image's configuration has a control character in %q", name+"="+value)
		}
	}
	return run, nil
}

// maxEnv is the most the kernel takes for one "NAME=VALUE" of a program's
// environment, the NUL that ends it included.
const maxEnv = 128 << 10

// EnvValue is the value a container's variable is given from the content of
// its file, less one newline at the end. Its errors never quote the value.
func EnvValue(name string, content []byte) (string, error) {
	value := strings.TrimSuffix(string(content), "\n")
	switch {
	case strings.Contains(value, "\x00"):
		return "", errors.New("the file has a NUL byte, which an environment variable cannot hold")
	case !utf8.ValidString(value):
		return "", errors.New("the file is not UTF-8 text")
	case len(name)+len("=")+len(value)+1 > maxEnv:
		return "", fmt.Errorf("the file is larger than an environment variable can be (%d bytes)", maxEnv)
	}
	return value, nil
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

// DHCP reports whether its address is the network's DHCP server's to give.
func (l *HostLink) DHCP() bool { return l != nil && l.Address == config.AddressDHCP }

// HostInterface is what the container calls its interface on a network of the
// host's: a NIC moved in keeps its name, and any other comes after those on
// the spec's networks.
func (ct *Container) HostInterface() string {
	return ctnet.Link{Kind: ct.HostLink.Kind, Parent: ct.HostLink.Parent}.Name(len(ct.NICs))
}

// OwnNetwork reports whether it has a network namespace of its own.
func (ct *Container) OwnNetwork() bool { return len(ct.NICs) > 0 || ct.HostLink != nil }

// PortNetwork is as a VM's: its first interface's.
func (ct *Container) PortNetwork() (network, ip string) {
	if ct.IP == "" || len(ct.NICs) == 0 {
		return "", ""
	}
	return ct.NICs[0].Network, ct.IP
}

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
		EnvFiles:     ct.EnvFiles,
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
		Ports:        ct.Ports,
	}
	if kind, parent := ct.HostLink(); kind != "" {
		spec.HostLink = &HostLink{Kind: kind, Parent: parent, MAC: ct.HostMAC, Address: ct.Address, Gateway: ct.Gateway}
		if kind == "bridge" {
			spec.HostLink.Tap = ExtraTap(c.Project, name, "container bridge "+parent)
		}
	}
	// No way out: no network with one, and no gateway on the host's, nor a
	// lease that may bring one.
	spec.Isolated = (len(ct.Networks) > 0 || spec.HostLink != nil) && ct.Gateway == "" && !spec.HostLink.DHCP()
	for _, n := range ct.Networks {
		nw := c.Networks[n]
		noRoute := nw.DefaultRoute != nil && !*nw.DefaultRoute
		if nw.Mode != config.ModeIsolated && nw.Mode != config.ModeSwitch && !noRoute {
			spec.Isolated = false
		}
	}
	for i, n := range ct.Networks {
		mac := ct.MAC
		if i > 0 {
			mac = ct.ExtraMACs[i-1]
		}
		spec.NICs = append(spec.NICs, NIC{Network: n, Bridge: BridgeName(c.Project, n), MAC: mac,
			Tap: ExtraTap(c.Project, name, "container network "+n), Switch: c.Networks[n].Mode == config.ModeSwitch})
	}
	unpublished := *spec
	unpublished.Ports = nil
	return Resource{
		Project: c.Project, Kind: KindContainer, Name: name,
		Hash: hash(ctSchema, &unpublished), Container: spec,
	}
}
