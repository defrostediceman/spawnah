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

// A console's output is full of carriage returns, colour and cursor movement,
// and arrives in arbitrary pieces.

const (
	// maxLine is the longest line passed on whole.
	maxLine = 4 << 10
	// lineRate and lineBurst bound what is passed on: a burst covers a
	// boot's worth of messages at once, and the rate a busy console after.
	lineRate  = 200 // lines a second
	lineBurst = 5000
	// idle is how long a line with no end is kept back before it is passed
	// on as it stands: a prompt, or the last thing printed before a hang.
	idle = time.Second
)

// escapes matches CSI, the OSC, DCS, APC and PM strings, and two-character
// escape sequences.
var escapes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b[\]P_^][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)

var unfinished = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*|[\]P_^][^\x07\x1b]*\x1b?)?$`)

// Lines is an io.Writer that passes what is written to it on to Out as
// lines of plain text, each with Prefix before it.
type Lines struct {
	Out    io.Writer
	Prefix string

	once    sync.Once
	mu      sync.Mutex
	buf     []byte
	wait    *time.Timer
	queue   chan []byte
	dropped int
	done    chan struct{}
	closing atomic.Bool
	now     func() time.Time
	sleep   func(time.Duration)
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

func (l *Lines) emit(line []byte) {
	line = escapes.ReplaceAll(line, nil)
	clean := make([]byte, 0, len(l.Prefix)+len(line)+1)
	clean = append(clean, l.Prefix...)
	text := false
	for len(line) > 0 {
		r, size := utf8.DecodeRune(line)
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
