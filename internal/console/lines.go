// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// A VM's console is a terminal: what the guest prints is full of carriage
// returns, colours and cursor movement, and is not divided into lines until
// a newline happens to arrive. A log wants lines of text. Lines makes the
// one into the other, for a console that is also kept in the journal.
//
// It stands between a guest, which may print anything at any rate, and the
// host's log, so it takes care of three things beyond the splitting. What
// reaches the log is plain text: no control sequence a terminal would act
// on, and nothing that is not valid UTF-8. The guest cannot fill the log:
// lines are passed on at a bounded rate and the rest are dropped and
// counted. And the log cannot hold the guest up: a log that is slow to take
// lines loses them, it does not make the console wait.

const (
	// maxLine is the longest line passed on whole. A guest that prints
	// without ever ending a line must not grow the buffer without limit.
	maxLine = 4 << 10
	// lineRate and lineBurst bound what is passed on: a burst covers a
	// boot's worth of messages at once, and the rate a busy console after.
	lineRate  = 200 // lines a second
	lineBurst = 5000
	// idle is how long a line with no end is kept back before it is passed
	// on as it stands: a prompt, or the last thing printed before a hang.
	idle = time.Second
)

// escapes matches terminal control sequences: CSI ("ESC [ ... letter"), the
// strings OSC, DCS, APC and PM ("ESC ] or P or _ or ^ ... BEL or ESC \"),
// and the two-character ones. What it leaves of a sequence that was never
// finished is only the sequence's own text.
var escapes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b[\]P_^][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// unfinished matches a control sequence that the end of the text cuts short.
var unfinished = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*|[\]P_^][^\x07\x1b]*\x1b?)?$`)

// Lines is an io.Writer that passes what is written to it on to Out as
// lines of plain text, each with Prefix before it. Close it when done.
type Lines struct {
	Out    io.Writer
	Prefix string

	once sync.Once
	mu   sync.Mutex
	buf  []byte
	wait *time.Timer
	// queue holds lines on their way to Out, and dropped counts those that
	// found it full.
	queue   chan []byte
	dropped int
	done    chan struct{}
	closing atomic.Bool
	// now and sleep are the clock, for tests.
	now   func() time.Time
	sleep func(time.Duration)
}

func (l *Lines) start() {
	l.once.Do(func() {
		l.queue = make(chan []byte, lineBurst)
		l.done = make(chan struct{})
		if l.now == nil {
			l.now, l.sleep = time.Now, time.Sleep
		}
		go l.drain()
	})
}

// drain writes queued lines to Out, no faster than lineRate once a burst is
// spent. Being behind is what fills the queue, and a full queue is what
// drops lines.
func (l *Lines) drain() {
	defer close(l.done)
	tokens, last := float64(lineBurst), l.now()
	for line := range l.queue {
		now := l.now()
		tokens = min(lineBurst, tokens+now.Sub(last).Seconds()*lineRate)
		last = now
		// At the end what is queued is written out without the pacing: it
		// is bounded, and the VM's unit is waiting to stop.
		if tokens < 1 && !l.closing.Load() {
			l.sleep(time.Second / lineRate)
			tokens = 1
			last = l.now()
		}
		tokens--
		_, _ = l.Out.Write(line)
	}
}

func (l *Lines) Write(p []byte) (int, error) {
	l.start()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	for {
		// A carriage return ends a line as a newline does: what follows it
		// overwrites the line on a terminal, and is the next line in a log.
		i := bytes.IndexAny(l.buf, "\n\r")
		switch {
		case i >= 0 && i <= maxLine:
			l.emit(l.buf[:i])
			l.buf = l.buf[i+1:]
		case len(l.buf) > maxLine:
			// An over-long line is passed on in pieces, cut where neither a
			// control sequence nor a character is left in two halves.
			cut := maxLine
			if loc := unfinished.FindIndex(l.buf[:cut]); loc != nil && loc[0] > 0 {
				cut = loc[0]
			}
			for back := 0; back < utf8.UTFMax && cut > 1 && !utf8.RuneStart(l.buf[cut]); back++ {
				cut--
			}
			l.emit(l.buf[:cut])
			l.buf = l.buf[cut:]
		default:
			if l.wait != nil {
				l.wait.Stop()
			}
			if len(l.buf) > 0 {
				l.wait = time.AfterFunc(idle, l.flush)
			}
			return len(p), nil
		}
	}
}

// flush passes on what has been written since the last line ended.
func (l *Lines) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buf) > 0 {
		l.emit(l.buf)
		l.buf = nil
	}
}

// Close passes on what is left and waits for it to be written.
func (l *Lines) Close() {
	l.start()
	l.flush()
	l.closing.Store(true)
	l.mu.Lock()
	if l.wait != nil {
		l.wait.Stop()
	}
	// The last word on what was dropped is waited for: the queue is being
	// emptied, so there will be room.
	if l.dropped > 0 {
		l.queue <- l.droppedNotice()
		l.dropped = 0
	}
	close(l.queue)
	l.mu.Unlock()
	<-l.done
}

// emit queues one line. Callers hold l.mu.
func (l *Lines) emit(line []byte) {
	line = escapes.ReplaceAll(line, nil)
	clean := make([]byte, 0, len(l.Prefix)+len(line)+1)
	clean = append(clean, l.Prefix...)
	text := false
	for len(line) > 0 {
		r, size := utf8.DecodeRune(line)
		// Kept: what is printable, and a tab. Dropped: the control
		// characters of both ranges, which a terminal may act on, and bytes
		// that are not UTF-8, which a log would store as binary.
		if r == '\t' || r >= ' ' && r != 0x7f && (r < 0x80 || r > 0x9f) && (r != utf8.RuneError || size > 1) {
			clean = append(clean, line[:size]...)
			text = text || r != ' ' && r != '\t'
		}
		line = line[size:]
	}
	if !text {
		return
	}
	l.note()
	select {
	case l.queue <- append(clean, '\n'):
	default:
		l.dropped++
	}
}

// note says how many lines were dropped, once there is room to say it.
// Callers hold l.mu.
func (l *Lines) note() {
	if l.dropped == 0 {
		return
	}
	select {
	case l.queue <- l.droppedNotice():
		l.dropped = 0
	default:
	}
}

func (l *Lines) droppedNotice() []byte {
	return fmt.Appendf(nil, "%s(%d lines not kept: the VM printed them faster than its console is logged)\n", l.Prefix, l.dropped)
}
