// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package vmctl talks to a running VM through the varlink control socket
// systemd-vmspawn serves for it or, before systemd 261, QEMU's monitor.
package vmctl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// RuntimeDir is where systemd-vmspawn keeps each machine's sockets.
const RuntimeDir = "/run/systemd/vmspawn"

// SocketPath is a machine's control socket.
func SocketPath(runtimeDir, machine string) string {
	return filepath.Join(runtimeDir, machine, "control")
}

type reply struct {
	Error      string          `json:"error"`
	Parameters json.RawMessage `json:"parameters"`
}

// call makes one varlink method call: a JSON object each way, NUL-terminated.
func call(ctx context.Context, socket, method string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	req, err := json.Marshal(map[string]any{"method": method, "parameters": map[string]any{}})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(req, 0)); err != nil {
		return err
	}
	raw, err := bufio.NewReader(conn).ReadBytes(0)
	if err != nil {
		return fmt.Errorf("%s: reading reply: %w", method, err)
	}
	var r reply
	if err := json.Unmarshal(raw[:len(raw)-1], &r); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if r.Error != "" {
		return fmt.Errorf("%s: %s %s", method, r.Error, r.Parameters)
	}
	return nil
}

// VM is a VM to power off.
type VM struct {
	Machine string
	// RuntimeDirs are where its control socket may be: the unit stopping a
	// VM may be newer than the one that started it.
	RuntimeDirs []string
	// QMP is the socket of QEMU's that spawnah has it serve where
	// systemd-vmspawn has no control socket.
	QMP string
	// Alive reports whether the VM is running; nil if that is not known.
	Alive func() bool
}

func (v VM) alive() bool { return v.Alive != nil && v.Alive() }

// PowerOff asks the guest to shut down cleanly and waits until the VM is
// gone, which is when vmspawn removes its control socket. A VM that has gone
// already is not an error; one that is running and cannot be asked is.
func PowerOff(ctx context.Context, v VM) error {
	// A VM that has only just been started has no socket yet.
	give := time.Now().Add(Appear)
	for {
		for _, dir := range v.RuntimeDirs {
			if _, err := os.Stat(SocketPath(dir, v.Machine)); err == nil {
				return controlPowerOff(ctx, v.Machine, SocketPath(dir, v.Machine))
			}
		}
		if v.QMP != "" {
			var d net.Dialer
			if conn, err := d.DialContext(ctx, "unix", v.QMP); err == nil {
				defer conn.Close()
				if err := qmpPowerOff(ctx, v.Machine, conn); err != nil {
					return err
				}
				return v.waitGone(ctx)
			}
		}
		if !v.alive() {
			return nil
		}
		if time.Now().After(give) {
			return fmt.Errorf("%s: %w", v.Machine, errNoSocket)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", v.Machine, errNoSocket)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func controlPowerOff(ctx context.Context, machine, socket string) error {
	if err := call(ctx, socket, "io.systemd.MachineInstance.PowerOff"); err != nil {
		return err
	}
	// A guest early in boot misses the request, so it is asked again until it
	// goes.
	again := time.Now().Add(Again)
	for {
		if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(again) {
			// The socket goes with the VM, so a call that fails is most
			// often one made as it went.
			_ = call(ctx, socket, "io.systemd.MachineInstance.PowerOff")
			again = time.Now().Add(Again)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not power off: %w", machine, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Again is how long PowerOff waits before asking a guest again.
var Again = 5 * time.Second

// Appear is how long PowerOff waits for a running VM's socket.
var Appear = 10 * time.Second
