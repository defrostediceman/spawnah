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

// Run runs argv for someone at in and out, without handing it either: what
// it runs may be untrusted, and a host terminal it held on to would let it
// read what is typed there after it has gone, and write to it. On a terminal
// it gets a pseudo-terminal of its own, in a session of its own, with this
// one in raw mode and the bytes copied between them, so that Ctrl-C and the
// like reach it and only it, and its size follows this one's. Otherwise it
// gets pipes. It returns argv's exit status, 128 and the signal's number for
// one killed by a signal, as a shell does. mode can have it get one or the
// other whatever in is.
func Run(argv, environ []string, in, out *os.File, mode Mode) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // the caller's command
	cmd.Env = environ
	// Once it has ended, the copying to and from it is given this long to
	// finish: reading input that never ends, or output that something it
	// left behind holds open, would otherwise keep Run from returning.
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
		return status(cmd.Wait())
	}

	master, slave, err := openPTY()
	if err != nil {
		return 0, err
	}
	defer master.Close()
	resize := func() {
		if ws, err := unix.IoctlGetWinsize(int(in.Fd()), unix.TIOCGWINSZ); err == nil { //nolint:gosec // a descriptor fits an int
			_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws) //nolint:gosec // and so does this one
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

	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr.Setctty = true
	err = cmd.Start()
	_ = slave.Close()
	if err != nil {
		return 0, err
	}
	go func() { _, _ = io.Copy(master, in) }()
	copied := make(chan struct{})
	go func() {
		_, _ = io.Copy(out, master)
		close(copied)
	}()
	code, err := status(cmd.Wait())
	// What it wrote last is still to come. Something it left behind may
	// hold the terminal open for ever, so not for long.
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
