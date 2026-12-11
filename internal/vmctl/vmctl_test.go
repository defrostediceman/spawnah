// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package vmctl

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fakeVM(t *testing.T, reply string, exitAfter bool) (runtimeDir string, got chan string) {
	t.Helper()
	runtimeDir = t.TempDir()
	if err := os.Mkdir(filepath.Join(runtimeDir, "lab-web"), 0o755); err != nil {
		t.Fatal(err)
	}
	socket := SocketPath(runtimeDir, "lab-web")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, _ := bufio.NewReader(conn).ReadString(0)
		got <- strings.TrimSuffix(req, "\x00")
		_, _ = conn.Write([]byte(reply + "\x00"))
		if exitAfter {
			time.Sleep(50 * time.Millisecond)
			ln.Close()
			os.Remove(socket)
		}
	}()
	return runtimeDir, got
}

func TestPowerOff(t *testing.T) {
	dir, got := fakeVM(t, `{"parameters":{}}`, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Found in the second place looked, as after `ephemeral` is toggled.
	if err := PowerOff(ctx, VM{Machine: "lab-web", RuntimeDirs: []string{t.TempDir(), dir}}); err != nil {
		t.Fatal(err)
	}
	if req := <-got; req != `{"method":"io.systemd.MachineInstance.PowerOff","parameters":{}}` {
		t.Errorf("request = %s", req)
	}
}

func TestPowerOffNotRunning(t *testing.T) {
	if err := PowerOff(context.Background(), VM{Machine: "lab-web", RuntimeDirs: []string{t.TempDir()}, QMP: filepath.Join(t.TempDir(), "qmp"), Alive: func() bool { return false }}); err != nil {
		t.Errorf("machine that is not running: %v", err)
	}
}

func TestPowerOffError(t *testing.T) {
	dir, _ := fakeVM(t, `{"error":"io.systemd.MachineInstance.NotSupported","parameters":{}}`, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := PowerOff(ctx, VM{Machine: "lab-web", RuntimeDirs: []string{dir}})
	if err == nil || !strings.Contains(err.Error(), "NotSupported") {
		t.Errorf("err = %v", err)
	}
}

func TestPowerOffTimesOut(t *testing.T) {
	dir, _ := fakeVM(t, `{"parameters":{}}`, false) // accepts, never exits
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	err := PowerOff(ctx, VM{Machine: "lab-web", RuntimeDirs: []string{dir}})
	if err == nil || !strings.Contains(err.Error(), "did not power off") {
		t.Errorf("err = %v", err)
	}
}

// A guest that did not hear the first request, early in its boot, is asked
// again, and goes when it hears.
func TestPowerOffAsksAgain(t *testing.T) {
	old := Again
	Again = 100 * time.Millisecond
	t.Cleanup(func() { Again = old })
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lab-web"), 0o755); err != nil {
		t.Fatal(err)
	}
	socket := SocketPath(dir, "lab-web")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	calls := make(chan int, 1)
	go func() {
		for n := 1; ; n++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(conn).ReadString(0)
			_, _ = conn.Write([]byte(`{"parameters":{}}` + "\x00"))
			conn.Close()
			if n == 3 {
				calls <- n
				ln.Close()
				os.Remove(socket)
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := PowerOff(ctx, VM{Machine: "lab-web", RuntimeDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	if n := <-calls; n != 3 {
		t.Errorf("asked %d times", n)
	}
}

// A VM that is running but has no socket is not passed over in silence.
func TestPowerOffNoSocket(t *testing.T) {
	old := Appear
	Appear = 50 * time.Millisecond
	t.Cleanup(func() { Appear = old })
	err := PowerOff(context.Background(), VM{Machine: "lab-web", RuntimeDirs: []string{t.TempDir()}, QMP: filepath.Join(t.TempDir(), "qmp"), Alive: func() bool { return true }})
	if err == nil || !strings.Contains(err.Error(), "lab-web") || !strings.Contains(err.Error(), "power is cut") {
		t.Errorf("err = %v", err)
	}
}

// fakeQEMU answers on a QMP socket as QEMU does, and goes after it has been
// asked to power down so many times, or never.
func fakeQEMU(t *testing.T, after int, refuse bool) (vm VM, gone *atomic.Bool) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "qmp")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	gone = &atomic.Bool{}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(`{"QMP": {"version": {}, "capabilities": ["oob"]}}` + "\r\n"))
		ready, n := false, 0
		for in := bufio.NewScanner(conn); in.Scan(); {
			switch in.Text() {
			case `{"execute":"qmp_capabilities"}`:
				ready = true
			case `{"execute":"system_powerdown"}`:
				if !ready || refuse {
					_, _ = conn.Write([]byte(`{"error": {"class": "CommandNotFound", "desc": "not now"}}` + "\r\n"))
					continue
				}
				n++
				_, _ = conn.Write([]byte(`{"timestamp": {}, "event": "POWERDOWN"}` + "\r\n"))
			}
			_, _ = conn.Write([]byte(`{"return": {}}` + "\r\n"))
			if after > 0 && n == after {
				// What ran QEMU ends a little after it.
				time.AfterFunc(200*time.Millisecond, func() { gone.Store(true) })
				return
			}
		}
	}()
	return VM{Machine: "lab-web", RuntimeDirs: []string{t.TempDir()}, QMP: socket, Alive: func() bool { return !gone.Load() }}, gone
}

func TestPowerOffQMP(t *testing.T) {
	old := Again
	Again = 100 * time.Millisecond
	t.Cleanup(func() { Again = old })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Once, and by a guest that misses the first two.
	for _, after := range []int{1, 3} {
		vm, gone := fakeQEMU(t, after, false)
		if err := PowerOff(ctx, vm); err != nil || !gone.Load() {
			t.Errorf("after %d: %v, gone %v", after, err, gone.Load())
		}
	}
	vm, _ := fakeQEMU(t, 0, true)
	if err := PowerOff(ctx, vm); err == nil || !strings.Contains(err.Error(), "not now") {
		t.Errorf("refused: %v", err)
	}
	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	vm, _ = fakeQEMU(t, 0, false)
	if err := PowerOff(short, vm); err == nil || !strings.Contains(err.Error(), "did not power off") {
		t.Errorf("a guest that stays: %v", err)
	}
}
