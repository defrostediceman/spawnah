// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// rootShell serves an interactive shell whose prompt is root's and whose
// id says root, which the tests are not.
func rootShell(t *testing.T, shell string, extra ...string) string {
	t.Helper()
	dir := t.TempDir()
	// An id of its own, not a function: what is typed runs "command id".
	if err := os.WriteFile(filepath.Join(dir, "id"), []byte("#!/bin/sh\necho 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	rc := filepath.Join(dir, "rc")
	content := "PATH=" + dir + ":$PATH\nPS1='[root@vm ~]# '\n" + strings.Join(extra, "\n") + "\n"
	if err := os.WriteFile(rc, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "ENV=" + rc + " exec sh -i"
	if shell == "bash" {
		script = "exec bash --rcfile " + rc + " -i"
	}
	socket, _, _ := serve(t, script)
	waitPrompt(t, socket)
	return socket
}

func waitPrompt(t *testing.T, socket string) {
	t.Helper()
	for range 50 {
		if c, err := net.Dial("unix", socket); err == nil {
			r := newReader(c)
			shown, _ := r.settle(context.Background())
			_ = c.Close()
			if AtRootPrompt(shown) {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no prompt")
}

// runNext is runOn once the last command's shell prompts again, which on a busy
// machine can take longer than RunOnConsole waits.
func runNext(t *testing.T, socket, command string) (int, string, error) {
	t.Helper()
	waitPrompt(t, socket)
	return runOn(t, socket, command)
}

func runOn(t *testing.T, socket, command string) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := RunOnConsole(context.Background(), socket, command, &out, 5*time.Second)
	return code, out.String(), err
}

// A command typed at a shell's prompt: what it printed, without the lines
// typed or the prompt, and how it ended.
func TestRunOnConsole(t *testing.T) {
	for _, shell := range []string{"sh", "bash"} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				t.Skip(err)
			}
			socket := rootShell(t, shell)
			code, out, err := runOn(t, socket, "echo out; echo err >&2; printf 'no newline'; exit 3")
			if err != nil || code != 3 || out != "out\nerr\nno newline" {
				t.Errorf("code %d, err %v, out %q", code, err, out)
			}
			// Once more, at the prompt it left, with more than a read's
			// worth, which the markers may fall anywhere in.
			code, out, err = runNext(t, socket, "seq 1 20000")
			if err != nil || code != 0 || len(out) != 108894 || !strings.HasSuffix(out, "\n19999\n20000\n") {
				t.Errorf("code %d, err %v, %d bytes, ends %q", code, err, len(out), out[max(0, len(out)-20):])
			}
			// Keys the terminal and the shell act on reach the command as
			// they are: ^U, ^C, a tab, ^V, an escape, a newline.
			arg := "a\x15b\x03c\td\x16e\x1b#f\ng'h"
			code, out, err = runNext(t, socket, "printf '%s' '"+strings.ReplaceAll(arg, "'", `'\''`)+"' | od -An -c | tr -s ' '")
			want, _ := exec.Command("sh", "-c", `printf '%s' "$1" | od -An -c | tr -s ' '`, "sh", arg).Output()
			if err != nil || code != 0 || out != string(want) {
				t.Errorf("keys: code %d, err %v, out %q, want %q", code, err, out, want)
			}
			// A pager is not started, and nothing reads the console.
			code, out, err = runNext(t, socket, `echo "pager=$PAGER term=$TERM"; [ -t 0 ] || [ -t 1 ] || echo no-terminal`)
			if err != nil || code != 0 || out != "pager=cat term=dumb\nno-terminal\n" {
				t.Errorf("pager: code %d, err %v, out %q", code, err, out)
			}
		})
	}
}

// cancelOnce cancels when the command has printed want, or after 5s, which
// fails the test. The test calls what it returns once the command has ended.
func cancelOnce(t *testing.T, out *syncBuffer, want string, cancel context.CancelFunc) (wait func()) {
	t.Helper()
	seen := make(chan bool, 1)
	go func() {
		defer cancel()
		for range 250 {
			if strings.Contains(out.String(), want) {
				seen <- true
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		seen <- false
	}()
	return func() {
		t.Helper()
		if !<-seen {
			t.Errorf("never saw %q before the interrupt", want)
		}
	}
}

// Interrupted, it is on the console too, which is left at its prompt.
func TestRunOnConsoleInterrupted(t *testing.T) {
	socket := rootShell(t, "sh")
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	var out syncBuffer
	wait := cancelOnce(t, &out, "started", cancel)
	code, err := RunOnConsole(ctx, socket, "echo started; sleep 30; echo not-here", &out, 5*time.Second)
	wait()
	if err != nil || code != 130 || strings.TrimSuffix(out.String(), "^C") != "started\n" || time.Since(start) > 8*time.Second {
		t.Errorf("code %d, err %v, out %q, took %s", code, err, out.String(), time.Since(start))
	}
	if code, out, err := runNext(t, socket, "echo again"); err != nil || code != 0 || out != "again\n" {
		t.Errorf("after: code %d, err %v, out %q", code, err, out)
	}
}

// A root shell set up as some are: noclobber, and aliases for what is typed.
func TestRunOnConsoleShellSettings(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip(err)
	}
	socket := rootShell(t, "bash", "set -C", "shopt -s expand_aliases", "alias cat='echo ALIASED'", "alias printf=false", "alias base64=false")
	if code, out, err := runOn(t, socket, "echo fine"); err != nil || code != 0 || out != "fine\n" {
		t.Errorf("code %d, err %v, out %q", code, err, out)
	}
}

// Interrupted, a command that will not stop is left to it after a moment.
func TestRunOnConsoleInterruptIgnored(t *testing.T) {
	socket := rootShell(t, "sh")
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	var out syncBuffer
	wait := cancelOnce(t, &out, "x", cancel)
	code, err := RunOnConsole(ctx, socket, "trap '' INT PIPE; while :; do echo x 2>/dev/null; sleep 0.01; done", &out, 5*time.Second)
	wait()
	if err != nil || code != 130 || time.Since(start) > 10*time.Second {
		t.Errorf("code %d, err %v, took %s", code, err, time.Since(start))
	}
}

// A slow reader of its output is not dropped by the console's server,
// which does not wait on one.
func TestRunOnConsoleSlowOutput(t *testing.T) {
	socket := rootShell(t, "sh")
	var out slowWriter
	code, err := RunOnConsole(context.Background(), socket, "seq 1 100000", &out, 5*time.Second)
	if err != nil || code != 0 || !strings.HasSuffix(out.String(), "\n99999\n100000\n") {
		t.Errorf("code %d, err %v, %d bytes", code, err, out.Len())
	}
}

type slowWriter struct {
	bytes.Buffer
	slept bool
}

func (w *slowWriter) Write(p []byte) (int, error) {
	if !w.slept {
		w.slept = true
		time.Sleep(3 * time.Second)
	}
	return w.Buffer.Write(p)
}

// Nothing is typed, or nothing but the question, where no root shell waits.
func TestRunOnConsoleNoPrompt(t *testing.T) {
	for name, script := range map[string]string{
		"login":       "printf 'fedora login: '; sleep 30",
		"never quiet": "while :; do echo spam; sleep 0.05; done",
		// A prompt that looks like root's, of a shell that is not.
		"not root": "PS1='# ' exec sh -i",
		// Nor something else that prompts so, such as a database.
		"database": "printf 'postgres=# '; cat >/dev/null",
		// Nor one that, asked, prints and never stops.
		"flood": "printf '# '; read l; while :; do echo flood; done",
	} {
		t.Run(name, func(t *testing.T) {
			socket, _, _ := serve(t, script)
			time.Sleep(300 * time.Millisecond)
			start := time.Now()
			if _, _, err := runOn(t, socket, "echo typed"); !errors.Is(err, ErrNoPrompt) || time.Since(start) > 8*time.Second {
				t.Errorf("%v, took %s", err, time.Since(start))
			}
		})
	}
}

func TestRunOnConsoleBusy(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "console")
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(socket), "exec.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runOn(t, socket, "true"); !errors.Is(err, ErrConsoleBusy) {
		t.Errorf("busy: %v", err)
	}
	if _, _, err := runOn(t, socket, strings.Repeat("x", MaxConsoleCommand+1)); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("long: %v", err)
	}
}

// fakeConsole answers RunOnConsole as a shell would, each reply in one write:
// first, then the prompt after a pause, then the marker, the output and the
// end together, as a busy host's console often delivers them.
func fakeConsole(t *testing.T, first string, pause time.Duration) string {
	return fakeShell(t, first, pause, func(w io.Writer, id string) {
		_, _ = w.Write([]byte("\r\nSPAWNAH-OUT-" + id + "\r\nhello\r\n\r\nSPAWNAH-END-" + id + " 7\r\n[root@vm ~]# "))
	})
}

// fakeShell is fakeConsole with the command's reply written by run.
func fakeShell(t *testing.T, first string, pause time.Duration, run func(w io.Writer, id string)) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "console")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(first))
		time.Sleep(pause)
		_, _ = conn.Write([]byte("[root@vm ~]# "))
		typed := bufio.NewReader(conn)
		ready, _ := typed.ReadString('\r')
		m := regexp.MustCompile(`SPAWNAH-READY- ([0-9a-f]{32})`).FindStringSubmatch(ready)
		if m == nil {
			return
		}
		_, _ = conn.Write([]byte("\r\nSPAWNAH-READY-" + m[1] + "\r\n"))
		_, _ = typed.ReadString('\r')
		run(conn, m[1])
	}()
	return socket
}

// Output in the same read as the marker before it is kept, and a prompt that
// comes a moment after the last command's end is waited for.
func TestRunOnConsoleTiming(t *testing.T) {
	for name, c := range map[string]struct {
		first string
		pause time.Duration
	}{
		"one read":    {"", 0},
		"late prompt": {"\r\nSPAWNAH-END-x 0\r\n", 700 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, err := runOn(t, fakeConsole(t, c.first, c.pause), "echo hello; exit 7")
			if err != nil || code != 7 || out != "hello\n" {
				t.Errorf("code %d, err %v, out %q", code, err, out)
			}
		})
	}
}

// What a running command printed is passed on as it comes, not held back until
// more follows: only what could begin the end's marker, here "\r\nSPAWN", waits.
func TestRunOnConsoleNotHeldBack(t *testing.T) {
	release := make(chan struct{})
	socket := fakeShell(t, "", 0, func(w io.Writer, id string) {
		_, _ = w.Write([]byte("\r\nSPAWNAH-OUT-" + id + "\r\nstarted\r\nSPAWN"))
		<-release
		_, _ = w.Write([]byte("AH\r\n\r\nSPAWNAH-END-" + id + " 0\r\n[root@vm ~]# "))
	})
	var out syncBuffer
	done := make(chan error, 1)
	var code int
	go func() {
		var err error
		code, err = RunOnConsole(context.Background(), socket, "echo started; sleep 1; echo SPAWNAH", &out, 5*time.Second)
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for out.String() != "started" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := out.String(); got != "started" {
		t.Errorf("while running: %q", got)
	}
	close(release)
	if err := <-done; err != nil || code != 0 || out.String() != "started\nSPAWNAH\n" {
		t.Errorf("code %d, err %v, out %q", code, err, out.String())
	}
}

func TestAtRootPrompt(t *testing.T) {
	for shown, want := range map[string]bool{
		"boot\r\n[root@fedora ~]# ":         true,
		"\x1b]3008;start=x\x1b\\[root@x]# ": true,
		"[root@fedora ~]# ls":               false,
		"[root@fedora ~]# \r\n[  12.3] usb": false,
		"fedora login: ":                    false,
		"[user@fedora ~]$ ":                 false,
		"":                                  false,
		"\x1b[?1049h~\r\n~\r\n# ":           false, // an editor's screen
		"\x1b[?1049h~\x1b[?1049l\r\n# ":     true,
	} {
		if got := AtRootPrompt([]byte(shown)); got != want {
			t.Errorf("%q: %v", shown, got)
		}
	}
}

// Read a byte at a time, the output before the end marker is passed on
// whole and in order, with none of the marker in it, wherever the reads split
// it: a false start of the marker, a CR at a read's end, a lone CR.
func TestUntilByteAtATime(t *testing.T) {
	mark := []byte("\r\nSPAWNAH-END-0123456789abcdef0123456789abcdef ")
	for _, body := range []string{
		"", "hello\r\n", "50%\r", "x\r\r\n", "\r", "\r\n\r\nSPAWN",
		"\r\nSPAWNAH-X\r\n", "\r\nSPAWNAH-END-0123\r\n", "\u20acuro\r\n",
	} {
		server, client := net.Pipe()
		go func() {
			for _, b := range []byte(body + string(mark) + "0\r\n") {
				if _, err := server.Write([]byte{b}); err != nil {
					return
				}
			}
		}()
		var got bytes.Buffer
		tail, err := newReader(client).until(context.Background(), mark, time.Now().Add(10*time.Second), func(b []byte) error {
			if bytes.Contains(b, []byte("SPAWNAH-END-0123456789")) {
				t.Errorf("%q: the marker is passed on: %q", body, b)
			}
			got.Write(b)
			return nil
		})
		server.Close()
		client.Close()
		if err != nil {
			t.Errorf("%q: %v", body, err)
			continue
		}
		if got.String() != body {
			t.Errorf("%q: passed on %q", body, got.String())
		}
		if !bytes.HasPrefix(append(tail, '0'), []byte("0")) {
			t.Errorf("%q: after the marker: %q", body, tail)
		}
	}
}
