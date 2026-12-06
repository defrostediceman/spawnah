// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// ErrNotRunning is returned by Attach when the VM has no console to attach to.
var ErrNotRunning = errors.New("no console: the VM is not running")

// ParseKey reads a control key written as "^]" or "^A": the detach key of a
// client's own choosing, for a terminal that keeps the usual one to itself.
func ParseKey(s string) (byte, error) {
	if len(s) == 2 && s[0] == '^' {
		c := s[1]
		if c >= 'a' && c <= 'z' {
			c -= 0x20 // ^a is ^A
		}
		switch {
		case c == 'M', c == 'J', c == '[', c == 'I', c == 'H':
			return 0, fmt.Errorf("%s is a key the guest needs: Enter, Escape, Tab or Backspace", s)
		case c >= 'A' && c <= '_':
			return c & 0x1f, nil
		}
	}
	return 0, fmt.Errorf("%q is not a control key: write it as ^A or ^]", s)
}

// keyName is how a control key is written.
func keyName(key byte) string { return "Ctrl-" + string(rune(key|0x40)) }

// Attach connects in and out to the console served at socket until the
// detach key is typed, in ends, or the VM goes away. When in is a terminal
// it is put in raw mode for the session, so every other key is sent on.
func Attach(socket string, in *os.File, out io.Writer, detach byte) error {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotRunning
		}
		return err
	}
	defer conn.Close()

	restore, isTerminal := makeRaw(in)
	defer restore()
	if isTerminal {
		fmt.Fprintf(out, "Attached. Detach with %s.\r\n", keyName(detach))
	}

	gone := make(chan struct{})
	go func() {
		_, _ = io.Copy(out, conn)
		close(gone)
	}()

	typed := make(chan error, 1)
	go func() { typed <- forward(conn, in, detach) }()

	select {
	case <-gone:
		restore()
		fmt.Fprintln(out, "\nConsole closed: the VM stopped.")
		return nil
	case err := <-typed:
		restore()
		if isTerminal {
			fmt.Fprintln(out, "\nDetached.")
		}
		return err
	}
}

// forward sends what is typed to the console and returns when the detach key
// is typed or in ends.
func forward(conn net.Conn, in io.Reader, detach byte) error {
	buf := make([]byte, 4<<10)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			data := buf[:n]
			i := bytes.IndexByte(data, detach)
			if i >= 0 {
				data = data[:i]
			}
			if _, werr := conn.Write(data); werr != nil {
				return nil // the VM went away; Attach reports it
			}
			if i >= 0 {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// makeRaw puts f in raw mode if it is a terminal and returns a function that
// puts it back, safe to call more than once.
func makeRaw(f *os.File) (restore func(), isTerminal bool) {
	fd := int(f.Fd())
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return func() {}, false
	}
	raw := *old
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return func() {}, false
	}
	done := false
	return func() {
		if !done {
			done = true
			_ = unix.IoctlSetTermios(fd, unix.TCSETS, old)
		}
	}, true
}
