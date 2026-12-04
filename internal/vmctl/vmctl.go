// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package vmctl talks to a running VM through the varlink control socket
// systemd-vmspawn serves for it.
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

// SocketPath is a machine's control socket. runtimeDir is RuntimeDir unless
// vmspawn was started with another in $RUNTIME_DIRECTORY; either way it makes
// a directory there named after the machine.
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

// PowerOff asks the guest to shut down cleanly and waits until the VM is
// gone, which is when vmspawn removes its control socket. A machine that is
// not running is already off. The error when ctx ends first tells the caller
// the VM is still up; systemd then stops what is left.
//
// The machine's socket is looked for in each of runtimeDirs: the unit that
// stops a VM may be a newer one than started it, with another idea of where
// vmspawn keeps its sockets.
func PowerOff(ctx context.Context, machine string, runtimeDirs ...string) error {
	socket := ""
	for _, dir := range runtimeDirs {
		if _, err := os.Stat(SocketPath(dir, machine)); err == nil {
			socket = SocketPath(dir, machine)
			break
		}
	}
	if socket == "" {
		return nil
	}
	if err := call(ctx, socket, "io.systemd.MachineInstance.PowerOff"); err != nil {
		return err
	}
	for {
		if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not power off: %w", machine, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}
