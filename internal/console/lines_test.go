// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// logged runs what is written through a Lines and returns what came out.
func logged(t *testing.T, pieces ...string) string {
	t.Helper()
	var out safeBuffer
	l := &Lines{Out: &out, Prefix: "console: "}
	for _, piece := range pieces {
		if _, err := l.Write([]byte(piece)); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()
	return out.String()
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestLines(t *testing.T) {
	// Written in pieces that do not end where lines do, with what a booting
	// guest prints: carriage returns, colour, a window title, a terminal
	// query, blank lines, a prompt with no newline.
	got := logged(t,
		"[  OK  ] Started \x1b[0;1;39msshd.ser", "vice\x1b[0m.\r\n\r\n",
		"\x1b]0;root@web\x07\x1bP+q6E616D65\x1b\\login: ", "\n", "\tindented\x00\x08 line\n", "no newline yet")
	want := "console: [  OK  ] Started sshd.service.\nconsole: login: \nconsole: \tindented line\nconsole: no newline yet\n"
	if got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}

	// A progress bar that only ever returns the carriage is a line a step.
	if got := logged(t, " 10%\r 20%\r 30%\rdone\n"); got != "console:  10%\nconsole:  20%\nconsole:  30%\nconsole: done\n" {
		t.Errorf("carriage returns: %q", got)
	}

	// Nothing a terminal would act on, and nothing that is not UTF-8.
	got = logged(t, "a\xff\xfeb \xc2\x9b31mred c\x9bd \x1b]0;never ended\n", "caf\xc3\xa9\n")
	if strings.ContainsRune(got, 0x1b) || strings.ContainsRune(got, 0x9b) || !utf8.ValidString(got) || !strings.Contains(got, "console: café\n") {
		t.Errorf("unclean: %q", got)
	}
}

func TestLinesCutsLongLinesWhole(t *testing.T) {
	// Every byte of a line that never ends comes out, in pieces.
	digits := strings.Repeat("0123456789", 1000)
	got := strings.ReplaceAll(strings.ReplaceAll(logged(t, digits), "console: ", ""), "\n", "")
	if got != digits {
		t.Errorf("%d bytes out of %d; first difference at %d", len(got), len(digits), firstDiff(got, digits))
	}
	// So does a long line that has its end, however it arrives.
	for _, line := range strings.Split(strings.TrimSuffix(logged(t, strings.Repeat("y", 30000)+"\n"), "\n"), "\n") {
		if len(line) > maxLine+len("console: ") {
			t.Errorf("a line of %d bytes was passed on whole", len(line))
		}
	}
	// A cut never falls inside a control sequence or a character.
	got = logged(t, strings.Repeat("x", maxLine-3)+"\x1b[0;1;31mRED\x1b[0m\n")
	if strings.Contains(got, "[0") || strings.Contains(got, "31m") || !strings.Contains(got, "RED") {
		t.Errorf("a control sequence was cut in two: %q", got[len(got)-60:])
	}
	got = logged(t, strings.Repeat("x", maxLine-1)+"é and more\n")
	if !utf8.ValidString(got) || !strings.Contains(strings.ReplaceAll(strings.ReplaceAll(got, "console: ", ""), "\n", ""), "xé and more") {
		t.Errorf("a character was cut in two: %q", got[len(got)-40:])
	}
}

func firstDiff(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// A guest that prints faster than lines are passed on loses lines, and is
// told how many; it is never made to wait, and what is kept is bounded.
func TestLinesDropsWhatItCannotKeep(t *testing.T) {
	var out safeBuffer
	release := make(chan struct{})
	slow := writerFunc(func(p []byte) (int, error) {
		<-release
		return out.Write(p)
	})
	l := &Lines{Out: slow, Prefix: "console: "}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 3*lineBurst; i++ {
			_, _ = l.Write([]byte("flood\n"))
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a log that takes nothing held the console up")
	}
	close(release)
	// The clock is real, so only the burst is waited for.
	_, _ = l.Write([]byte("after\n"))
	l.Close()
	got := out.String()
	if n := strings.Count(got, "flood"); n > lineBurst+2 {
		t.Errorf("%d lines kept; the queue holds %d", n, lineBurst)
	}
	if !strings.Contains(got, "lines not kept") {
		t.Errorf("nothing said about the lines that were dropped")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A line with no end is passed on once nothing has followed it for a moment.
func TestLinesPassesOnAnIdlePrompt(t *testing.T) {
	var out safeBuffer
	l := &Lines{Out: &out, Prefix: "console: "}
	_, _ = l.Write([]byte("login: "))
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "login:") {
		if time.Now().After(deadline) {
			t.Fatal("the prompt was never passed on")
		}
		time.Sleep(50 * time.Millisecond)
	}
	l.Close()
}
