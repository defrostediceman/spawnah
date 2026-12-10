// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package capture streams what crosses a bridge as pcap.
package capture

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

// Source gives the frames seen on one interface.
type Source interface {
	// Read puts the next frame, or as much as fits, in buf. wire is its
	// length on the wire. It returns ErrNoFrame when none came in a short
	// while, so that a reader can see it is to stop.
	Read(buf []byte) (n, wire int, at time.Time, err error)
	// Drops is how many frames the kernel dropped, its queue being full.
	Drops() uint64
	Close() error
}

// ErrNoFrame is a Read that waited and saw nothing.
var ErrNoFrame = errors.New("no frame")

// Limits end a capture, at whichever comes first.
type Limits struct {
	// Snaplen is the most of each frame that is kept.
	Snaplen int
	// Duration is how long it may run.
	Duration time.Duration
	// Bytes is the most it may write, headers included.
	Bytes int64
}

// MaxSnaplen is the largest a frame may be kept, as tcpdump's default.
const MaxSnaplen = 262144

// Stats are what a capture did.
type Stats struct {
	Frames  uint64
	Bytes   int64
	Dropped uint64 // here, unsent as the caller read too slowly
	Kernel  uint64 // by the kernel, before they could be read
	// Ended says why it ended.
	Ended string
}

// queueBytes bounds what is read and not yet written: beyond it, frames
// are dropped.
const queueBytes = 16 << 20

// writeTimeout is how long one write may wait on a caller that reads
// nothing.
var writeTimeout = 30 * time.Second

// Stream writes a pcap of what src gives to w until a limit is reached, ctx
// ends, hangUp is closed, or a write fails. A write under way when the time
// is up may take writeTimeout more. The caller closes src.
func Stream(ctx context.Context, src Source, w io.Writer, l Limits, hangUp <-chan struct{}) (Stats, error) {
	var st Stats
	if l.Snaplen <= 0 || l.Snaplen > MaxSnaplen {
		l.Snaplen = MaxSnaplen
	}
	write := func(b []byte) error {
		if d, ok := w.(interface{ SetWriteDeadline(time.Time) error }); ok {
			// Not cut short at l.Duration, which would end the stream partway
			// through a frame.
			_ = d.SetWriteDeadline(time.Now().Add(writeTimeout))
		}
		_, err := w.Write(b)
		if err == nil {
			st.Bytes += int64(len(b))
		}
		return err
	}
	if err := write(fileHeader(l.Snaplen)); err != nil {
		st.Ended = "the caller stopped reading"
		return st, err
	}

	frames := make(chan []byte, 4096)
	quit := make(chan struct{})
	readerDone := make(chan error, 1)
	var queued atomic.Int64
	var dropped atomic.Uint64
	go func() {
		buf := make([]byte, MaxSnaplen)
		for {
			select {
			case <-quit:
				readerDone <- nil
				return
			default:
			}
			n, wire, at, err := src.Read(buf)
			if errors.Is(err, ErrNoFrame) {
				continue
			}
			if err != nil {
				readerDone <- err
				return
			}
			n = min(n, l.Snaplen)
			if queued.Load()+int64(recordHeaderLen+n) > queueBytes {
				dropped.Add(1)
				continue
			}
			rec := make([]byte, recordHeaderLen+n)
			putRecordHeader(rec, at, n, wire)
			copy(rec[recordHeaderLen:], buf[:n])
			select {
			case frames <- rec:
				queued.Add(int64(len(rec)))
			default:
				dropped.Add(1)
			}
		}
	}()
	var readerErr error
	stopped := false
	stop := func(why string) {
		st.Ended = why
		close(quit)
		if !stopped {
			readerErr = <-readerDone
		}
		st.Dropped = dropped.Load()
		st.Kernel = src.Drops()
	}

	timer := time.NewTimer(l.Duration)
	defer timer.Stop()
	for {
		// With a frame waiting too, the select below may take either: what
		// ends the capture goes first.
		select {
		case <-ctx.Done():
			stop("the server stopped")
			return st, nil
		case <-hangUp:
			stop("the caller hung up")
			return st, nil
		case <-timer.C:
			stop("max_seconds")
			return st, nil
		default:
		}
		select {
		case <-ctx.Done():
			stop("the server stopped")
			return st, nil
		case <-hangUp:
			stop("the caller hung up")
			return st, nil
		case <-timer.C:
			stop("max_seconds")
			return st, nil
		case readerErr = <-readerDone:
			// The reader stopped on its own: the interface went.
			stopped = true
			stop("the network went down")
			st.Dropped += uint64(len(frames))
			return st, readerErr
		case rec := <-frames:
			queued.Add(-int64(len(rec)))
			if st.Bytes+int64(len(rec)) > l.Bytes {
				stop("max_bytes")
				return st, nil
			}
			if err := write(rec); err != nil {
				stop("the caller stopped reading")
				return st, nil
			}
			st.Frames++
		}
	}
}

const recordHeaderLen = 16

// fileHeader is pcap's, little-endian, in microseconds, of Ethernet frames.
func fileHeader(snaplen int) []byte {
	h := make([]byte, 24)
	binary.LittleEndian.PutUint32(h[0:], 0xa1b2c3d4)
	binary.LittleEndian.PutUint16(h[4:], 2)
	binary.LittleEndian.PutUint16(h[6:], 4)
	binary.LittleEndian.PutUint32(h[16:], uint32(snaplen)) //nolint:gosec // at most MaxSnaplen
	binary.LittleEndian.PutUint32(h[20:], 1)               // LINKTYPE_ETHERNET
	return h
}

func putRecordHeader(b []byte, at time.Time, n, wire int) {
	binary.LittleEndian.PutUint32(b[0:], uint32(at.Unix()))            //nolint:gosec // seconds until 2106
	binary.LittleEndian.PutUint32(b[4:], uint32(at.Nanosecond()/1000)) //nolint:gosec // under a million
	binary.LittleEndian.PutUint32(b[8:], uint32(n))                    //nolint:gosec // at most MaxSnaplen
	binary.LittleEndian.PutUint32(b[12:], uint32(max(wire, n)))        //nolint:gosec // a frame's length
}
