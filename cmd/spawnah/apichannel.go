// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"syscall"

	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/defrostediceman/spawnah/internal/varlink"
)

// attachChannel connects the caller to the VM's agent channel. One caller
// at a time: QEMU takes one, and a second would sit unanswered behind it.
func (s *apiServer) attachChannel(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if !c.Upgrade {
		return nil, varlink.InvalidParameter("upgrade")
	}
	project, rec, err := s.project(p.Namespace)
	if err != nil {
		return nil, err
	}
	id := "vm." + p.Name
	if rec == nil {
		return nil, notFound(id)
	}
	existing, err := host.Discover(s.e.unitDir, project)
	if err != nil {
		return nil, err
	}
	var vm *resource.VM
	for _, x := range existing {
		if x.ID() == id {
			vm = &resource.VM{}
			if err := json.Unmarshal([]byte(x.Spec), vm); err != nil {
				return nil, err
			}
		}
	}
	if vm == nil {
		return nil, notFound(id)
	}
	// What the VM was made with, not what the spec says now: the port is
	// there only once the VM has been made again with it.
	if !vm.AgentChannel {
		return nil, invalidSpec(id, id+" has no agent channel", "give it agent_channel = true, and Apply")
	}
	machine := resource.MachineName(project, p.Name)
	release, err := s.channelLock(machine, id)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", s.e.agentSocket(machine))
	if err != nil {
		release()
		return nil, notRunning(id)
	}
	s.console, s.readOnly, s.release = conn, false, release
	return map[string]any{}, nil
}

func notRunning(id string) error {
	return invalidSpec(id, id+" is not running", "start it with Start")
}

// channelLock keeps a VM's channel to one caller, until the process ends.
func (s *apiServer) channelLock(machine, id string) (func(), error) {
	f, err := os.OpenFile(s.e.agentSocket(machine)+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // beneath spawnah's own directory
	if errors.Is(err, os.ErrNotExist) {
		// No runtime directory.
		return nil, notRunning(id)
	}
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a descriptor fits an int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, apiError("ChannelBusy", map[string]string{"id": id})
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// agentSocket is where a VM's agent channel is served.
func (e env) agentSocket(machine string) string {
	if e.consoleDir != "" {
		return e.consoleDir + "/" + machine + ".agent"
	}
	return unit.AgentSocket(machine)
}
