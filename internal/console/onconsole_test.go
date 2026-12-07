// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A command typed at a shell's prompt: what it printed, without the line
// typed or the prompt, and how it ended.
func TestRunOnConsole(t *testing.T) {
	socket, _, _ := serve(t, "PS1='# ' exec sh -i")
	time.Sleep(500 * time.Millisecond) // for the prompt
	ctx := context.Background()
	var out bytes.Buffer
	code, err := RunOnConsole(ctx, socket, "echo out; echo err >&2; printf 'no newline'; exit 3", &out, 5*time.Second)
	if err != nil || code != 3 || out.String() != "out\nerr\nno newline" {
		t.Errorf("code %d, err %v, out %q", code, err, out.String())
	}
	// Once more, at the prompt it left, with more than a read's worth.
	out.Reset()
	time.Sleep(200 * time.Millisecond)
	code, err = RunOnConsole(ctx, socket, "seq 1 20000", &out, 5*time.Second)
	if err != nil || code != 0 || out.Len() != 108894 || !bytes.HasSuffix(out.Bytes(), []byte("\n19999\n20000\n")) {
		t.Errorf("code %d, err %v, %d bytes, ends %q", code, err, out.Len(), out.Bytes()[max(0, out.Len()-20):])
	}

	// Not while another is running on it.
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(socket), "exec.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := RunOnConsole(ctx, socket, "true", &out, time.Second); !errors.Is(err, ErrConsoleBusy) {
		t.Errorf("busy: %v", err)
	}
}

// Nothing is typed at a console that is not at a prompt.
func TestRunOnConsoleNoPrompt(t *testing.T) {
	socket, _, _ := serve(t, "printf 'fedora login: '; sleep 30")
	time.Sleep(300 * time.Millisecond)
	var out bytes.Buffer
	if _, err := RunOnConsole(context.Background(), socket, "true", &out, time.Second); !errors.Is(err, ErrNoPrompt) {
		t.Errorf("login prompt: %v", err)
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
