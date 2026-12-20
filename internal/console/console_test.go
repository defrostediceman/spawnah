// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type result struct {
	code int
	err  error
}

func serve(t *testing.T, script string) (socket string, cancel context.CancelFunc, done chan result) {
	t.Helper()
	socket = filepath.Join(t.TempDir(), "vm", "console")
	s := &Server{Socket: socket, Argv: []string{"sh", "-c", script}, Logf: t.Logf}
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan result, 1)
	go func() {
		code, err := s.Run(ctx)
		done <- result{code, err}
	}()
	t.Cleanup(cancel)
	for range 100 {
		if _, err := os.Stat(socket); err == nil {
			return socket, cancel, done
		}
		select {
		case r := <-done:
			t.Fatalf("server exited before serving: %+v", r)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("console socket never appeared")
	return
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitFor(t *testing.T, out *syncBuffer, want string) {
	t.Helper()
	for range 250 {
		if strings.Contains(out.String(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("never saw %q in:\n%s", want, out.String())
}

func TestAttachSeesScrollbackAndTypes(t *testing.T) {
	socket, _, _ := serve(t, "echo booted; stty -echo; while read line; do echo \"got:$line\"; done")
	time.Sleep(200 * time.Millisecond) // let "booted" be printed before anyone attaches

	in, typist, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer typist.Close()
	out := &syncBuffer{}
	attached := make(chan error, 1)
	go func() { attached <- Attach(socket, in, out, Detach) }()

	waitFor(t, out, "booted") // printed before this client attached
	if _, err := typist.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, "got:hello")

	// The detach key ends the session and is not typed into the VM.
	if _, err := typist.Write([]byte("par\x1dtial\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-attached:
		if err != nil {
			t.Errorf("Attach: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detach key did not end the session")
	}

	// The VM is still there for the next client, which sees the history.
	again := &syncBuffer{}
	in2, typist2, _ := os.Pipe()
	defer typist2.Close()
	go func() { _ = Attach(socket, in2, again, Detach) }()
	waitFor(t, again, "got:hello")
	if strings.Contains(again.String(), "tial") {
		t.Errorf("input after the detach key reached the VM:\n%s", again.String())
	}
}

func TestServerDropsDetachByte(t *testing.T) {
	socket, _, _ := serve(t, "stty -echo; while read line; do echo \"got:$line\"; done")
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A raw writer to the socket, not our client, sending the byte that
	// would make systemd-vmspawn kill the VM.
	if _, err := conn.Write([]byte("a\x1d\x1d\x1db\n")); err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	go func() { _, _ = io.Copy(out, conn) }()
	waitFor(t, out, "got:ab")
}

func TestExitCodeAndClientNotice(t *testing.T) {
	socket, _, done := serve(t, "read line; exit 3")
	in, typist, _ := os.Pipe()
	defer typist.Close()
	out := &syncBuffer{}
	attached := make(chan error, 1)
	go func() { attached <- Attach(socket, in, out, Detach) }()
	time.Sleep(200 * time.Millisecond)
	if _, err := typist.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}

	select {
	case r := <-done:
		if r.err != nil || r.code != 3 {
			t.Errorf("server result = %+v, want exit code 3", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not exit with its command")
	}
	select {
	case <-attached:
	case <-time.After(5 * time.Second):
		t.Fatal("client stayed attached to a VM that stopped")
	}
	if !strings.Contains(out.String(), "the VM stopped") {
		t.Errorf("client was not told the VM stopped:\n%s", out.String())
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Errorf("socket left behind: %v", err)
	}
}

func TestCancelTerminatesCommand(t *testing.T) {
	trapped := filepath.Join(t.TempDir(), "trapped")
	_, cancel, done := serve(t, "trap 'exit 7' TERM; : >'"+trapped+"'; while :; do sleep 0.1; done")
	for try := 0; ; try++ {
		if _, err := os.Stat(trapped); err == nil {
			break
		}
		if try == 250 {
			t.Fatal("the command never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case r := <-done:
		if r.err != nil || r.code != 7 {
			t.Errorf("result = %+v, want the command's own exit code 7", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the command")
	}
}

func TestAttachNotRunning(t *testing.T) {
	err := Attach(filepath.Join(t.TempDir(), "console"), os.Stdin, io.Discard, Detach)
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("err = %v", err)
	}
}

// A client that chose its own detach key leaves with that one, and the
// usual key neither ends its session nor reaches the VM.
func TestAttachWithAnotherDetachKey(t *testing.T) {
	socket, _, _ := serve(t, "stty -echo; while read line; do echo \"got:$line\"; done")
	in, typist, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer typist.Close()
	out := &syncBuffer{}
	attached := make(chan error, 1)
	go func() { attached <- Attach(socket, in, out, 0x01) }()

	if _, err := typist.Write([]byte("a\x1db\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, "got:ab")
	if _, err := typist.Write([]byte("\x01")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-attached:
		if err != nil {
			t.Errorf("Attach: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the chosen detach key did not end the session")
	}
}

func TestParseKey(t *testing.T) {
	for in, want := range map[string]byte{"^]": 0x1d, "^A": 0x01, "^a": 0x01, "^_": 0x1f} {
		if got, err := ParseKey(in); err != nil || got != want {
			t.Errorf("ParseKey(%q) = %#x, %v; want %#x", in, got, err, want)
		}
	}
	for _, in := range []string{"", "A", "^", "^AB", "^M", "^j", "^[", "^i", "^H", "^1", "^@", "^}", "^~"} {
		if got, err := ParseKey(in); err == nil {
			t.Errorf("ParseKey(%q) = %#x; want an error", in, got)
		}
	}
	if keyName(0x1d) != "Ctrl-]" || keyName(0x01) != "Ctrl-A" {
		t.Errorf("keyName: %s, %s", keyName(0x1d), keyName(0x01))
	}
}
