// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package resource

import (
	"math"

	"github.com/defrostediceman/spawnah/internal/config"
)

// ctSchema is mixed into every container's Hash, as vmSchema is into VMs'.
const ctSchema = "1"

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
}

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
	}
	return Resource{
		Project: c.Project, Kind: KindContainer, Name: name,
		Hash: hash(ctSchema, spec), Container: spec,
	}
}
