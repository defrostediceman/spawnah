// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package capture

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

// fakeSource gives n frames of size bytes, then nothing, or err.
type fakeSource struct {
	mu     sync.Mutex
	n      int
	size   int
	err    error
	closed bool
}

func (f *fakeSource) Read(buf []byte) (int, int, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n == 0 {
		if f.err != nil {
			return 0, 0, time.Time{}, f.err
		}
		time.Sleep(time.Millisecond)
		return 0, 0, time.Time{}, ErrNoFrame
	}
	f.n--
	for i := range f.size {
		buf[i] = byte(i)
	}
	return f.size, f.size, time.Unix(1700000000, 123456000), nil
}

func (f *fakeSource) Drops() uint64 { return 7 }
func (f *fakeSource) Close() error  { f.closed = true; return nil }

// records reads a pcap back: its snaplen and each record's lengths.
func records(t *testing.T, b []byte) (snaplen uint32, caps, wires []uint32) {
	t.Helper()
	if len(b) < 24 || binary.LittleEndian.Uint32(b) != 0xa1b2c3d4 || binary.LittleEndian.Uint32(b[20:]) != 1 {
		t.Fatalf("not a pcap of Ethernet: %x", b[:min(len(b), 24)])
	}
	snaplen = binary.LittleEndian.Uint32(b[16:])
	for b = b[24:]; len(b) > 0; {
		if len(b) < 16 {
			t.Fatalf("a record cut short: %d bytes", len(b))
		}
		if sec, usec := binary.LittleEndian.Uint32(b), binary.LittleEndian.Uint32(b[4:]); sec != 1700000000 || usec != 123456 {
			t.Errorf("time %d.%06d", sec, usec)
		}
		c, w := binary.LittleEndian.Uint32(b[8:]), binary.LittleEndian.Uint32(b[12:])
		caps, wires = append(caps, c), append(wires, w)
		b = b[16+c:]
	}
	return snaplen, caps, wires
}

func TestStream(t *testing.T) {
	never := make(chan struct{})
	t.Run("snaplen and duration", func(t *testing.T) {
		var out bytes.Buffer
		st, err := Stream(context.Background(), &fakeSource{n: 3, size: 1500}, &out, Limits{Snaplen: 100, Duration: 300 * time.Millisecond, Bytes: 1 << 20}, never)
		if err != nil || st.Ended != "max_seconds" || st.Frames != 3 || st.Kernel != 7 || st.Bytes != int64(out.Len()) {
			t.Fatalf("%v %+v", err, st)
		}
		snap, caps, wires := records(t, out.Bytes())
		if snap != 100 || len(caps) != 3 || caps[0] != 100 || wires[0] != 1500 {
			t.Errorf("snaplen %d, records %v %v", snap, caps, wires)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		var out bytes.Buffer
		// The header, and room for two records of 16+100 but not a third.
		st, err := Stream(context.Background(), &fakeSource{n: 10, size: 100}, &out, Limits{Duration: time.Minute, Bytes: 24 + 2*116 + 50}, never)
		if err != nil || st.Ended != "max_bytes" || st.Frames != 2 || out.Len() != 24+2*116 {
			t.Fatalf("%v %+v %d", err, st, out.Len())
		}
		records(t, out.Bytes())
	})
	t.Run("hang up", func(t *testing.T) {
		gone := make(chan struct{})
		close(gone)
		st, err := Stream(context.Background(), &fakeSource{}, io.Discard, Limits{Duration: time.Minute, Bytes: 1 << 20}, gone)
		if err != nil || st.Ended != "the caller hung up" {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("interface gone", func(t *testing.T) {
		down := errors.New("network is down")
		st, err := Stream(context.Background(), &fakeSource{n: 1, size: 60, err: down}, io.Discard, Limits{Duration: time.Minute, Bytes: 1 << 20}, never)
		if !errors.Is(err, down) || st.Ended != "the network went down" {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("caller stops reading", func(t *testing.T) {
		r, w := io.Pipe()
		_ = r.Close()
		st, err := Stream(context.Background(), &fakeSource{n: 1, size: 60}, w, Limits{Duration: time.Minute, Bytes: 1 << 20}, never)
		if err == nil || st.Ended != "the caller stopped reading" {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("slow caller drops, never blocks the reader", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			// Reads slowly: the reader outruns it and has to drop.
			buf := make([]byte, 64<<10)
			for {
				time.Sleep(5 * time.Millisecond)
				if _, err := pr.Read(buf); err != nil {
					return
				}
			}
		}()
		st, err := Stream(context.Background(), &fakeSource{n: 50000, size: 1500}, pw, Limits{Duration: 500 * time.Millisecond, Bytes: 1 << 40}, never)
		_ = pr.Close()
		if err != nil || st.Dropped == 0 || st.Frames == 0 {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("a write under way at the end is not cut", func(t *testing.T) {
		w := &deadlineWriter{slow: 200 * time.Millisecond}
		st, err := Stream(context.Background(), &fakeSource{n: 1, size: 100}, w, Limits{Duration: 50 * time.Millisecond, Bytes: 1 << 20}, never)
		if err != nil || st.Frames != 1 || w.missed {
			t.Fatalf("%v %+v, deadline passed: %v", err, st, w.missed)
		}
		records(t, w.b.Bytes())
	})
	t.Run("a caller that reads nothing", func(t *testing.T) {
		defer func(d time.Duration) { writeTimeout = d }(writeTimeout)
		writeTimeout = 50 * time.Millisecond
		caller, w := net.Pipe()
		defer caller.Close()
		st, err := Stream(context.Background(), &fakeSource{n: 1, size: 60}, w, Limits{Duration: time.Minute, Bytes: 1 << 20}, never)
		if !errors.Is(err, os.ErrDeadlineExceeded) || st.Ended != "the caller stopped reading" {
			t.Fatalf("%v %+v", err, st)
		}
	})
	t.Run("the end goes before waiting frames", func(t *testing.T) {
		// Each write outlasts the capture, and there is always a frame.
		for range 20 {
			w := &deadlineWriter{slow: 5 * time.Millisecond}
			st, err := Stream(context.Background(), &fakeSource{n: 1 << 30, size: 60}, w, Limits{Duration: time.Millisecond, Bytes: 1 << 20}, never)
			if err != nil || st.Ended != "max_seconds" || st.Frames > 1 {
				t.Fatalf("%v %+v", err, st)
			}
		}
	})
}

// deadlineWriter takes a while over each record, and cuts one its deadline
// passes in.
type deadlineWriter struct {
	b      bytes.Buffer
	slow   time.Duration
	by     time.Time
	missed bool
}

func (w *deadlineWriter) SetWriteDeadline(t time.Time) error { w.by = t; return nil }

func (w *deadlineWriter) Write(b []byte) (int, error) {
	if w.b.Len() > 0 {
		time.Sleep(w.slow)
	}
	if time.Now().After(w.by) {
		w.missed = true
		n, _ := w.b.Write(b[:len(b)/2])
		return n, os.ErrDeadlineExceeded
	}
	return w.b.Write(b)
}
