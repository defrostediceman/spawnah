// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Without a terminal the command gets pipes, never the files themselves.
func TestRunWithPipes(t *testing.T) {
	in, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.WriteString("from stdin\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	code, err := Run([]string{"/bin/sh", "-c", "read l; echo got $l; ls -l /proc/self/fd/0 | grep -c pipe; exit 3"}, nil, in, w, Auto)
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if err != nil || code != 3 || !strings.Contains(string(out), "got from stdin\n1\n") {
		t.Errorf("code %d, err %v, out %q", code, err, out)
	}
	// Input that never ends does not keep it waiting once the command has.
	never, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	start := time.Now()
	if code, err := Run([]string{"/bin/sh", "-c", "exit 2"}, nil, never, w, Auto); code != 2 || err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("endless input: code %d, err %v, took %s", code, err, time.Since(start))
	}
	if code, _ := Run([]string{"/bin/sh", "-c", "kill -TERM $$"}, nil, in, w, Auto); code != 128+15 {
		t.Errorf("killed: code %d", code)
	}
}

// lockedBuffer is written by one goroutine and read by another.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// On a terminal it gets one of its own, sized as this one, in a session of
// its own: not this terminal.
func TestRunOnTerminal(t *testing.T) {
	master, slave, err := openPTY()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	// Closed at the end only: Run's copying of input is still reading it.
	defer master.Close()
	defer slave.Close()
	name, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(slave.Fd())))
	out := &lockedBuffer{}
	go func() { _, _ = io.Copy(out, master) }()
	code, err := Run([]string{"/bin/sh", "-c", "tty; stty size; exit 5"}, nil, slave, slave, Auto)
	if err != nil || code != 5 {
		t.Fatalf("code %d, err %v", code, err)
	}
	for i := 0; i < 100 && !strings.Contains(out.String(), "24 80"); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if got := out.String(); !strings.Contains(got, "/dev/pts/") || strings.Contains(got, name+"\r\n") || !strings.Contains(got, "24 80") {
		t.Errorf("out %q (this terminal %s)", got, name)
	}
}

// -t gives a terminal without one; -i pipes on one.
func TestRunModes(t *testing.T) {
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/dev/ptmx"); err == nil {
		code, err := Run([]string{"/bin/sh", "-c", "tty; exit 4"}, nil, in, w, Terminal)
		if err != nil || code != 4 {
			t.Errorf("terminal: code %d, err %v", code, err)
		}
	}
	master, slave, err := openPTY()
	if err != nil {
		_ = w.Close()
		t.Skipf("no pseudo-terminal: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	if code, err := Run([]string{"/bin/sh", "-c", "ls -l /proc/self/fd/0 | grep -c pipe; exit 6"}, nil, slave, w, Pipes); err != nil || code != 6 {
		t.Errorf("pipes: code %d, err %v", code, err)
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "/dev/pts/") || !strings.HasSuffix(string(out), "\n1\n") {
		t.Errorf("out %q", out)
	}
}

// -t with input that ends: the end reaches what it runs, which does not
// see the input again.
func TestRunTerminalInputEnds(t *testing.T) {
	if _, err := os.Stat("/dev/ptmx"); err != nil {
		t.Skip("no pseudo-terminal")
	}
	in, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.WriteString("one\nlast"); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var code int
	go func() {
		code, err = Run([]string{"/bin/sh", "-c", "cat; exit 4"}, nil, in, w, Terminal)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("did not end")
	}
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if err != nil || code != 4 || string(out) != "one\r\nlast" {
		t.Errorf("code %d, err %v, out %q", code, err, out)
	}
}

// Ctrl-C at a terminal that is not made raw reaches what it runs.
func TestRunPassesSignals(t *testing.T) {
	never, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	go func() {
		time.Sleep(500 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()
	code, err := Run([]string{"/bin/sh", "-c", "trap 'exit 9' INT; while :; do sleep 0.1; done"}, nil, never, os.Stderr, Pipes)
	if err != nil || code != 9 {
		t.Errorf("code %d, err %v", code, err)
	}
}
