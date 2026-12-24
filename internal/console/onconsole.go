// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// ErrNoPrompt is returned by RunOnConsole when the console did not answer
// as a root shell at its prompt does, so that the command was not typed.
var ErrNoPrompt = errors.New("the console is not at a root shell's prompt")

// ErrConsoleBusy is returned by RunOnConsole when another command is being
// run on the same console.
var ErrConsoleBusy = errors.New("another command is running on the console")

// MaxConsoleCommand is the longest command RunOnConsole types: the line it
// makes, with the command encoded, must fit a terminal's 4095 bytes.
const MaxConsoleCommand = 2048

const (
	// settle is how long the console must be quiet for what it last showed
	// to be taken as all of it; settleMax, how long that may take at most.
	settle, settleMax = 300 * time.Millisecond, 2 * time.Second
	// shownMax is how much of that is kept: the end is what counts.
	shownMax = 4 << 10
	grace    = 5 * time.Second
)

// RunOnConsole types a shell command at a VM's console and copies its combined
// output to out. It types only at an idle root prompt, encodes the command, and
// uses `command NAME` and `>|` so aliases and noclobber cannot change it.
func RunOnConsole(ctx context.Context, socket, command string, out io.Writer, begin time.Duration) (int, error) {
	if len(command) > MaxConsoleCommand {
		return 0, fmt.Errorf("the command is longer than the %d bytes that can be typed at a console", MaxConsoleCommand)
	}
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
	r := newReader(conn)

	if err := r.prompt(ctx); err != nil {
		return 0, err
	}

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return 0, err
	}
	id := hex.EncodeToString(nonce)
	// A leading space keeps a line out of bash's history where it is set to.
	ready := " [ \"$(command id -u)\" = 0 ] && command printf '\\n%s%s\\n' SPAWNAH-READY- " + id + "\r"
	if err := write(conn, ready); err != nil {
		return 0, err
	}
	rest, err := r.until(ctx, []byte("SPAWNAH-READY-"+id+"\r\n"), time.Now().Add(begin), nil)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, ErrNoPrompt
	}
	r.unread(rest)

	script := base64.StdEncoding.EncodeToString([]byte(command))
	// ^C reaches the command, which ends; the shell around it only notes it,
	// and says so.
	run := " ( f=$(command mktemp) && trap 'command rm -f \"$f\" \"$f.rc\"' EXIT && trap : INT &&" +
		" command printf %s " + script + " | command base64 -d >|\"$f\" &&" +
		" command printf '\\n%s%s\\n' SPAWNAH-OUT- " + id + " &&" +
		" { PAGER=cat SYSTEMD_PAGER=cat SYSTEMD_COLORS=0 TERM=dumb command sh \"$f\" </dev/null 2>&1; echo $? >|\"$f.rc\"; } | command cat;" +
		" command printf '\\n%s%s %s\\n' SPAWNAH-END- " + id + " \"$(command cat \"$f.rc\" 2>/dev/null || echo 130)\" )\r"
	if err := write(conn, run); err != nil {
		return 0, err
	}

	// From here it is read to the end, which an interruption only brings
	// sooner: ^C on the console, and a moment for it to say how it ended.
	var mu sync.Mutex
	var deadline time.Time
	stop := context.AfterFunc(ctx, func() {
		_ = write(conn, "\x03")
		mu.Lock()
		deadline = time.Now().Add(grace)
		mu.Unlock()
		r.nudge()
	})
	defer stop()
	until := func(at time.Time) func() time.Time {
		return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			if !deadline.IsZero() && (at.IsZero() || deadline.Before(at)) {
				return deadline
			}
			return at
		}
	}
	interrupted := func(err error) (int, error) {
		if ctx.Err() != nil {
			return 128 + int(unix.SIGINT), nil
		}
		return 0, err
	}

	rest, err = r.until(context.Background(), []byte("SPAWNAH-OUT-"+id+"\r\n"), time.Time{}, nil, until(time.Now().Add(begin)))
	if err != nil {
		return interrupted(fmt.Errorf("the command was typed at the console, but did not start: %w", err))
	}
	r.unread(rest)
	tail, err := r.until(context.Background(), []byte("\r\nSPAWNAH-END-"+id+" "), time.Time{}, func(b []byte) error {
		_, err := out.Write(crlf(b))
		return err
	}, until(time.Time{}))
	if err != nil {
		return interrupted(fmt.Errorf("the console stopped before the command ended: %w", err))
	}
	status, err := r.line(tail, 16, until(time.Now().Add(grace)))
	if err != nil {
		return interrupted(err)
	}
	code, err := strconv.Atoi(status)
	if err != nil || code < 0 || code > 255 {
		return 0, fmt.Errorf("the console gave no exit status: %q", status)
	}
	return code, nil
}

func write(conn net.Conn, s string) error {
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := conn.Write([]byte(s))
	return err
}

const readerMax = 8 << 20

var errTooFast = errors.New("the console printed faster than its output was taken, by 8 MiB")

// reader drains the console socket continuously, since the broker drops a
// client that falls behind.
type reader struct {
	mu   sync.Mutex
	buf  []byte
	err  error
	more chan struct{}
}

func newReader(conn net.Conn) *reader {
	r := &reader{more: make(chan struct{}, 1)}
	go func() {
		b := make([]byte, 32<<10)
		for {
			n, err := conn.Read(b)
			r.mu.Lock()
			r.buf = append(r.buf, b[:n]...)
			if err == nil && len(r.buf) > readerMax {
				err = errTooFast
			}
			if err != nil {
				r.err = err
			}
			r.mu.Unlock()
			r.nudge()
			if err != nil {
				return
			}
		}
	}()
	return r
}

func (r *reader) nudge() {
	select {
	case r.more <- struct{}{}:
	default:
	}
}

// unread puts back what came after a marker in the same read, for the next
// until to see first.
func (r *reader) unread(b []byte) {
	if len(b) == 0 {
		return
	}
	r.mu.Lock()
	r.buf = append(append([]byte(nil), b...), r.buf...)
	r.mu.Unlock()
	r.nudge()
}

func (r *reader) take() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.buf
	r.buf = nil
	if len(b) > 0 {
		return b, nil
	}
	return nil, r.err
}

func (r *reader) wait(ctx context.Context, deadline time.Time) error {
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		t := time.NewTimer(time.Until(deadline))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case <-r.more:
		return nil
	case <-timeout:
		return os.ErrDeadlineExceeded
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *reader) settle(ctx context.Context) ([]byte, error) {
	var shown []byte
	end := time.Now().Add(settleMax)
	for {
		b, err := r.take()
		if err != nil {
			return nil, err
		}
		shown = append(shown, b...)
		if len(shown) > shownMax {
			shown = append(shown[:0], shown[len(shown)-shownMax:]...)
		}
		quiet := time.Now().Add(settle)
		if quiet.After(end) {
			// A console that never stops: what it shows is not a prompt.
			return nil, ErrNoPrompt
		}
		if err := r.wait(ctx, quiet); errors.Is(err, os.ErrDeadlineExceeded) {
			if b, _ := r.take(); len(b) == 0 {
				return shown, nil
			} else {
				shown = append(shown, b...)
			}
		} else if err != nil {
			return nil, err
		}
	}
}

// prompt waits for the console to settle at a root prompt. A shell may finish
// a command and print its prompt a moment later, so quiet without a prompt is
// waited out: about twice settleMax at most, as each settle has its own.
func (r *reader) prompt(ctx context.Context) error {
	var shown []byte
	end := time.Now().Add(settleMax)
	for {
		b, err := r.settle(ctx)
		if err != nil {
			return err
		}
		shown = append(shown, b...)
		if len(shown) > shownMax {
			shown = append(shown[:0], shown[len(shown)-shownMax:]...)
		}
		if AtRootPrompt(shown) {
			return nil
		}
		if err := r.wait(ctx, end); errors.Is(err, os.ErrDeadlineExceeded) {
			return ErrNoPrompt
		} else if err != nil {
			return err
		}
	}
}

func (r *reader) until(ctx context.Context, mark []byte, deadline time.Time, each func([]byte) error, more ...func() time.Time) ([]byte, error) {
	var pending []byte
	for {
		b, err := r.take()
		pending = append(pending, b...)
		if i := bytes.Index(pending, mark); i >= 0 {
			if each != nil && i > 0 {
				if err := each(pending[:i]); err != nil {
					return nil, err
				}
			}
			return pending[i+len(mark):], nil
		}
		// Only what could begin the marker waits for more; a CR, for the LF
		// that may follow it.
		if cut := len(pending) - markStart(pending, mark); cut > 0 {
			if pending[cut-1] == '\r' {
				cut--
			}
			if each != nil && cut > 0 {
				if err := each(pending[:cut]); err != nil {
					return nil, err
				}
			}
			pending = append(pending[:0], pending[cut:]...)
		}
		if err != nil {
			return nil, err
		}
		d := deadline
		for _, m := range more {
			if t := m(); !t.IsZero() && (d.IsZero() || t.Before(d)) {
				d = t
			}
		}
		// Checked whether more came or not: a console that never stops
		// must not keep it from giving up.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !d.IsZero() && !time.Now().Before(d) {
			return nil, os.ErrDeadlineExceeded
		}
		if len(b) > 0 {
			continue
		}
		if err := r.wait(ctx, d); err != nil {
			return nil, err
		}
	}
}

// markStart is the length of the longest end of b that mark starts with,
// short of the whole mark, which the caller finds itself.
func markStart(b, mark []byte) int {
	for n := min(len(b), len(mark)-1); n > 0; n-- {
		if bytes.HasSuffix(b, mark[:n]) {
			return n
		}
	}
	return 0
}

func (r *reader) line(have []byte, maxLen int, deadline func() time.Time) (string, error) {
	for {
		if i := bytes.IndexByte(have, '\r'); i >= 0 {
			return string(have[:i]), nil
		}
		if len(have) > maxLen {
			return "", fmt.Errorf("the console gave no exit status: %q", have[:maxLen])
		}
		b, err := r.take()
		have = append(have, b...)
		if d := deadline(); !d.IsZero() && !time.Now().Before(d) {
			return "", fmt.Errorf("the console gave no exit status: %w", os.ErrDeadlineExceeded)
		}
		if len(b) > 0 {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("the console stopped before the command ended: %w", err)
		}
		if err := r.wait(context.Background(), deadline()); err != nil {
			return "", fmt.Errorf("the console gave no exit status: %w", err)
		}
	}
}

// AtRootPrompt reports whether output ends at an empty root shell prompt, not
// on an alternate screen.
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

func crlf(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}
