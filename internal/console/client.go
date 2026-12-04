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

// Attach connects in and out to the console served at socket until the
// detach key is typed, in ends, or the VM goes away. When in is a terminal
// it is put in raw mode for the session, so every key reaches the guest.
func Attach(socket string, in *os.File, out io.Writer) error {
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
		fmt.Fprint(out, "Attached. Detach with Ctrl-].\r\n")
	}

	gone := make(chan struct{})
	go func() {
		_, _ = io.Copy(out, conn)
		close(gone)
	}()

	typed := make(chan error, 1)
	go func() { typed <- forward(conn, in) }()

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
func forward(conn net.Conn, in io.Reader) error {
	buf := make([]byte, 4<<10)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			data := buf[:n]
			i := bytes.IndexByte(data, Detach)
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
