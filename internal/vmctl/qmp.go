// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// qmpPowerOff presses the guest's power button through QEMU's own monitor,
// and waits until QEMU is gone, which is when the connection ends.
func qmpPowerOff(ctx context.Context, machine string, conn net.Conn) error {
	type message struct {
		QMP    json.RawMessage `json:"QMP"`
		Return json.RawMessage `json:"return"`
		Error  *struct {
			Class string `json:"class"`
			Desc  string `json:"desc"`
		} `json:"error"`
	}
	// Closing the connection ends the reading.
	quit := make(chan struct{})
	defer close(quit)
	messages := make(chan message)
	go func() {
		defer close(messages)
		d := json.NewDecoder(conn)
		for {
			var m message
			if d.Decode(&m) != nil {
				return
			}
			select {
			case messages <- m:
			case <-quit:
				return
			}
		}
	}()
	ask := func(command string) {
		// One that fails is most often made as QEMU went, which ends the
		// reading too.
		_ = conn.SetWriteDeadline(time.Now().Add(Again))
		_, _ = conn.Write([]byte(`{"execute":"` + command + `"}` + "\n"))
	}

	asked := false
	again := time.NewTicker(Again)
	defer again.Stop()
	for {
		select {
		case m, ok := <-messages:
			switch {
			case !ok:
				return nil
			case m.Error != nil:
				return fmt.Errorf("%s: QEMU: %s: %s", machine, m.Error.Class, m.Error.Desc)
			case m.QMP != nil:
				ask("qmp_capabilities")
			case m.Return != nil && !asked:
				asked = true
				ask("system_powerdown")
			}
		case <-again.C:
			// A guest early in boot misses it.
			if asked {
				ask("system_powerdown")
			}
		case <-ctx.Done():
			if !asked {
				return fmt.Errorf("%s: QEMU did not answer: %w", machine, ctx.Err())
			}
			return fmt.Errorf("%s did not power off: %w", machine, ctx.Err())
		}
	}
}

// waitGone waits for what ran the VM to end too, as it may still have the
// VM's state to put away.
func (v VM) waitGone(ctx context.Context) error {
	for v.alive() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not power off: %w", v.Machine, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

// errNoSocket is why a guest could not be asked to shut down.
var errNoSocket = errors.New("its guest cannot be asked to shut down, so its power is cut, which may lose what it wrote last: " +
	"systemd-vmspawn made no control socket, as before systemd 261, and the VM was started without spawnah's own")
