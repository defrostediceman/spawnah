// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// ErrNoPrompt is returned by RunOnConsole when the console is not at a
// root shell's prompt, so that nothing was typed into it.
var ErrNoPrompt = errors.New("the console is not at a root shell's prompt")

// ErrConsoleBusy is returned by RunOnConsole when another command is being
// run on the same console.
var ErrConsoleBusy = errors.New("another command is running on the console")

// settle is how long RunOnConsole waits for what the console last showed.
const settle = 300 * time.Millisecond

// RunOnConsole runs a shell command on a VM's console, by typing it there as
// someone would, and copies what it prints to out, its standard output and
// error together. It returns the command's exit status.
//
// It is a last resort, for a guest that can be reached no other way. It only
// types when the console shows a root shell's prompt and nothing after it:
// not into an editor, a login prompt or a half-typed line. The command reads
// no input. What it prints comes between two markers, which carry a number
// made for this run; the line typed has them in another form, so that its
// echo is not taken for them.
func RunOnConsole(ctx context.Context, socket, command string, out io.Writer, begin time.Duration) (int, error) {
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(socket), "exec.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // a descriptor fits an int
		return 0, ErrConsoleBusy
	}

	conn, err := net.Dial("unix", socket)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	// What the console last showed comes first.
	var shown []byte
	buf := make([]byte, 32<<10)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(settle))
		n, err := conn.Read(buf)
		shown = append(shown, buf[:n]...)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			return 0, err
		}
	}
	if !AtRootPrompt(shown) {
		return 0, ErrNoPrompt
	}

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return 0, err
	}
	id := hex.EncodeToString(nonce)
	beginMark := []byte("SPAWNAH-BEGIN-" + id + "\r\n")
	endMark := []byte("\r\nSPAWNAH-END-" + id + " ")
	// The leading space keeps the line out of bash's history where it is
	// set to; echo is turned off for the rest of it.
	line := " stty -echo; printf '\\n%s%s\\n' SPAWNAH-BEGIN- " + id + "; ( " + command + " ) </dev/null 2>&1; " +
		"printf '\\n%s%s %d\\n' SPAWNAH-END- " + id + " $?; stty echo\r"
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(line)); err != nil {
		return 0, err
	}

	// Interrupted, it is interrupted on the console too, and given a moment
	// to say how it ended.
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			_, _ = conn.Write([]byte{3})
			time.Sleep(5 * time.Second)
			_ = conn.Close()
		case <-stopped:
		}
	}()

	var pending []byte
	started := false
	deadline := time.Now().Add(begin)
	for {
		if !started {
			_ = conn.SetReadDeadline(deadline)
		} else {
			_ = conn.SetReadDeadline(time.Time{})
		}
		n, err := conn.Read(buf)
		pending = append(pending, buf[:n]...)
		if !started {
			if i := bytes.Index(pending, beginMark); i >= 0 {
				started = true
				pending = pending[i+len(beginMark):]
			}
		}
		if started {
			if i := bytes.Index(pending, endMark); i >= 0 {
				rest := pending[i+len(endMark):]
				if j := bytes.IndexByte(rest, '\r'); j >= 0 {
					if _, err := out.Write(crlf(pending[:i])); err != nil {
						return 0, err
					}
					code, err := strconv.Atoi(string(rest[:j]))
					if err != nil {
						return 0, fmt.Errorf("the console gave no exit status: %q", rest[:j])
					}
					return code, nil
				}
				// The status has not all come yet.
			} else if cut := len(pending) - len(endMark) - 8; cut > 0 {
				// All but what could be the start of the end marker is
				// out, and never half of a line's end.
				if pending[cut-1] == '\r' {
					cut--
				}
				if _, err := out.Write(crlf(pending[:cut])); err != nil {
					return 0, err
				}
				pending = append(pending[:0], pending[cut:]...)
			}
		}
		if err != nil {
			if !started {
				return 0, ErrNoPrompt
			}
			if ctx.Err() != nil {
				return 128 + int(unix.SIGINT), nil
			}
			return 0, fmt.Errorf("the console closed before the command ended: %w", err)
		}
	}
}

// AtRootPrompt is whether a console's output ends at a root shell's prompt,
// with nothing typed after it, and not on the screen of its own that a
// program such as an editor switches to and back from.
func AtRootPrompt(shown []byte) bool {
	on, off := -1, -1
	for _, mode := range []string{"1049", "1047", "47"} {
		on = max(on, bytes.LastIndex(shown, []byte("\x1b[?"+mode+"h")))
		off = max(off, bytes.LastIndex(shown, []byte("\x1b[?"+mode+"l")))
	}
	if on > off {
		return false
	}
	last := shown
	if i := bytes.LastIndexAny(shown, "\r\n"); i >= 0 {
		last = shown[i+1:]
	}
	return bytes.HasSuffix(last, []byte("# "))
}

// crlf turns the terminal's line ends back into a program's.
func crlf(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}
