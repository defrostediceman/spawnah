// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package console keeps a VM's serial console reachable while the VM runs as
// a service. The server runs systemd-vmspawn on a pseudo-terminal and shares
// that terminal on a unix socket; the client attaches a real terminal to it.
package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Detach is the byte that ends a client's session unless the client chose
// another: Ctrl-], as in telnet and `virsh console`. It is never passed on
// to the VM whichever the client's is, because systemd-vmspawn kills the VM
// when it sees it three times in a row.
const Detach = 0x1d

// scrollback is how much recent output a newly attached client is shown.
const scrollback = 64 << 10

// SocketPath is where a machine's console is served.
func SocketPath(machine string) string {
	return filepath.Join("/run/spawnah", machine, "console")
}

type Server struct {
	// Socket is the unix socket to serve the console on.
	Socket string
	// Argv is the command to run on the pseudo-terminal.
	Argv []string
	Logf func(format string, args ...any)
	// Log, if set, is given everything the command prints, as it comes.
	Log io.Writer

	mu      sync.Mutex
	recent  []byte
	clients map[net.Conn]struct{}
}

// Run starts the command and serves its terminal until the command exits,
// returning its exit code. Cancelling ctx sends the command SIGTERM.
func (s *Server) Run(ctx context.Context) (int, error) {
	master, slave, err := openPTY()
	if err != nil {
		return 0, fmt.Errorf("allocating a terminal: %w", err)
	}
	defer master.Close()

	cmd := exec.Command(s.Argv[0], s.Argv[1:]...) //nolint:gosec // the command line is the unit's own
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	err = cmd.Start()
	_ = slave.Close()
	if err != nil {
		return 0, err
	}

	if err := os.MkdirAll(filepath.Dir(s.Socket), 0o700); err != nil {
		return 0, s.abort(cmd, err)
	}
	_ = os.Remove(s.Socket) // left by a run that was killed
	ln, err := net.Listen("unix", s.Socket)
	if err != nil {
		return 0, s.abort(cmd, err)
	}
	defer os.Remove(s.Socket)
	defer ln.Close()
	if err := os.Chmod(s.Socket, 0o600); err != nil {
		return 0, s.abort(cmd, err)
	}

	s.clients = map[net.Conn]struct{}{}
	go s.accept(ln, master)
	go s.output(master)

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err = <-exited:
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		err = <-exited
	}

	s.mu.Lock()
	for c := range s.clients {
		_ = c.Close()
	}
	s.mu.Unlock()

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

func (s *Server) abort(cmd *exec.Cmd, err error) error {
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return err
}

// output copies what the command prints to every client and remembers the
// most recent of it for clients that attach later.
func (s *Server) output(master *os.File) {
	buf := make([]byte, 32<<10)
	for {
		n, err := master.Read(buf)
		if n > 0 {
			if s.Log != nil {
				_, _ = s.Log.Write(buf[:n])
			}
			s.mu.Lock()
			s.recent = append(s.recent, buf[:n]...)
			if len(s.recent) > scrollback {
				s.recent = append(s.recent[:0], s.recent[len(s.recent)-scrollback:]...)
			}
			for c := range s.clients {
				// A client that stops reading must not stall the VM's console.
				_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if _, werr := c.Write(buf[:n]); werr != nil {
					_ = c.Close()
					delete(s.clients, c)
				}
			}
			s.mu.Unlock()
		}
		if err != nil {
			return // the command closed its terminal
		}
	}
}

func (s *Server) accept(ln net.Listener, master *os.File) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		// With a deadline, as in output: a client that does not read must
		// not hold up the console for the others.
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = conn.Write(s.recent)
		s.clients[conn] = struct{}{}
		s.mu.Unlock()
		go s.input(conn, master)
	}
}

// input copies a client's keystrokes to the command.
func (s *Server) input(conn net.Conn, master *os.File) {
	defer func() {
		s.mu.Lock()
		delete(s.clients, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()
	buf := make([]byte, 4<<10)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if _, werr := master.Write(withoutDetach(buf[:n])); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// withoutDetach drops the detach byte in place. Clients do not send it; this
// is so that nothing writing to the socket can kill the VM by accident.
func withoutDetach(b []byte) []byte {
	out := b[:0]
	for _, c := range b {
		if c != Detach {
			out = append(out, c)
		}
	}
	return out
}

// openPTY returns both ends of a new pseudo-terminal, sized like a serial
// terminal.
func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := int(master.Fd())
	if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err == nil {
		var n int
		if n, err = unix.IoctlGetInt(fd, unix.TIOCGPTN); err == nil {
			slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
		}
	}
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	_ = unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80})
	return master, slave, nil
}
