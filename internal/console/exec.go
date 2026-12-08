// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Run runs argv without handing it this terminal, which it could otherwise keep
// reading and writing after it ends.
func Run(argv, environ []string, in, out *os.File, mode Mode) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // the caller's command
	cmd.Env = environ
	// Copying gets this long after exit, so endless input or inherited output
	// cannot hold Run.
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	tty := false
	if mode != Pipes {
		var restore func()
		restore, tty = makeRaw(in)
		defer restore()
	}
	if !tty && mode != Terminal {
		// Wrapped, so that os/exec makes pipes and does not pass the files.
		cmd.Stdout = struct{ io.Writer }{out}
		cmd.Stderr = struct{ io.Writer }{os.Stderr}
		// Input is copied by a goroutine of its own, which Wait does not
		// wait for: it may be stuck reading input that never ends.
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return 0, err
		}
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		go func() {
			_, _ = io.Copy(stdin, in)
			_ = stdin.Close()
		}()
		// This terminal is as it was, so Ctrl-C here signals spawnah, and
		// what it runs is in a session of its own: it is passed on.
		defer passSignals(cmd.Process.Pid)()
		return status(cmd.Wait())
	}

	master, slave, err := openPTY()
	if err != nil {
		return 0, err
	}
	defer master.Close()
	resize := func() {
		// Input may not be the terminal when -t makes one; output may.
		for _, f := range []*os.File{in, out} {
			if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil { //nolint:gosec // a descriptor fits an int
				_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws) //nolint:gosec // and so does this one
				return
			}
		}
	}
	resize()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			resize()
		}
	}()

	if !tty {
		// Input that is not typed is not to be shown again as if it were.
		if t, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS); err == nil { //nolint:gosec // a descriptor fits an int
			t.Lflag &^= unix.ECHO
			_ = unix.IoctlSetTermios(int(slave.Fd()), unix.TCSETS, t) //nolint:gosec // and so does this one
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr.Setctty = true
	err = cmd.Start()
	_ = slave.Close()
	if err != nil {
		return 0, err
	}
	defer passSignals(cmd.Process.Pid)()
	go func() {
		last := &lastByte{w: master, b: '\n'}
		_, _ = io.Copy(last, in)
		if !tty {
			// End of non-terminal input is sent as ^D, twice after an
			// unterminated line.
			eof := []byte{4}
			if last.b != '\n' {
				eof = []byte{4, 4}
			}
			_, _ = master.Write(eof)
		}
	}()
	copied := make(chan struct{})
	go func() {
		_, _ = io.Copy(out, master)
		close(copied)
	}()
	code, err := status(cmd.Wait())
	select {
	case <-copied:
	case <-time.After(500 * time.Millisecond):
	}
	return code, err
}

// Mode is how Run connects what it runs: as podman exec's -t and -i do.
type Mode int

const (
	// Auto is a pseudo-terminal when in is a terminal, and pipes when not.
	Auto Mode = iota
	// Terminal is a pseudo-terminal, whatever in is: podman exec -t.
	Terminal
	// Pipes are pipes, whatever in is: podman exec -i.
	Pipes
)

type lastByte struct {
	w io.Writer
	b byte
}

func (l *lastByte) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		l.b = p[n-1]
	}
	return n, err
}

// passSignals forwards SIGINT, SIGTERM and SIGHUP to pid's process group until
// the returned function is called.
func passSignals(pid int) func() {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigs:
				if s, ok := sig.(syscall.Signal); ok {
					_ = syscall.Kill(-pid, s)
				}
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(sigs)
		close(done)
	}
}

func status(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return exit.ExitCode(), nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return 0, nil // it ended well; only its copying was cut short
	}
	return 0, err
}
