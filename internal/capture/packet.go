// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package capture

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// packetSource reads one interface through a packet socket.
type packetSource struct {
	fd  int
	oob []byte
}

// pollEvery is how long a Read waits for a frame before saying there was
// none.
const pollEvery = 200 * time.Millisecond

// Open reads every frame that crosses the bridge named, those between its
// ports as well as the host's own: the bridge is made promiscuous for as
// long as the source is open, and the kernel undoes that when it closes,
// however the process ends.
func Open(bridge string) (Source, error) {
	ifi, err := net.InterfaceByName(bridge)
	if err != nil {
		return nil, err
	}
	// Protocol 0 receives nothing until bound: no frame of another
	// interface slips in before the bind.
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("packet socket: %w", err)
	}
	s := &packetSource{fd: fd, oob: make([]byte, unix.CmsgSpace(16))}
	fail := func(what string, err error) (Source, error) {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%s on %s: %w", what, bridge, err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifi.Index}); err != nil {
		return fail("bind", err)
	}
	mreq := unix.PacketMreq{Ifindex: int32(ifi.Index), Type: unix.PACKET_MR_PROMISC} //nolint:gosec // an interface index fits
	if err := unix.SetsockoptPacketMreq(fd, unix.SOL_PACKET, unix.PACKET_ADD_MEMBERSHIP, &mreq); err != nil {
		return fail("promiscuous mode", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TIMESTAMP, 1); err != nil {
		return fail("timestamps", err)
	}
	tv := unix.NsecToTimeval(pollEvery.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return fail("receive timeout", err)
	}
	// Room for bursts while the caller catches up; root may exceed rmem_max.
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 8<<20)
	// Counting starts now: reading the statistics resets them.
	_, _ = unix.GetsockoptTpacketStats(fd, unix.SOL_PACKET, unix.PACKET_STATISTICS)
	return s, nil
}

func (s *packetSource) Read(buf []byte) (n, wire int, at time.Time, err error) {
	for {
		// MSG_TRUNC has the length on the wire returned, not what fit.
		wire, oobn, _, _, err := unix.Recvmsg(s.fd, buf, s.oob, unix.MSG_TRUNC)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN):
			return 0, 0, time.Time{}, ErrNoFrame
		case err != nil:
			return 0, 0, time.Time{}, err
		}
		return min(wire, len(buf)), wire, timestamp(s.oob[:oobn]), nil
	}
}

// timestamp is the kernel's from SO_TIMESTAMP, or now.
func timestamp(oob []byte) time.Time {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err == nil {
		for _, m := range msgs {
			// A struct timeval of 64-bit seconds and microseconds: spawnah
			// is built for amd64 and arm64 only.
			if m.Header.Level == unix.SOL_SOCKET && m.Header.Type == unix.SCM_TIMESTAMP && len(m.Data) >= 16 {
				sec := int64(binary.NativeEndian.Uint64(m.Data[0:]))  //nolint:gosec // the kernel's time_t
				usec := int64(binary.NativeEndian.Uint64(m.Data[8:])) //nolint:gosec // under a million
				return time.Unix(sec, usec*1000)
			}
		}
	}
	return time.Now()
}

func (s *packetSource) Drops() uint64 {
	st, err := unix.GetsockoptTpacketStats(s.fd, unix.SOL_PACKET, unix.PACKET_STATISTICS)
	if err != nil {
		return 0
	}
	return uint64(st.Drops)
}

// Close is safe to call more than once: the descriptor's number may be
// another's by the second.
func (s *packetSource) Close() error {
	if s.fd < 0 {
		return nil
	}
	fd := s.fd
	s.fd = -1
	return unix.Close(fd)
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }
