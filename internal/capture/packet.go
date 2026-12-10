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
	s := &packetSource{fd: fd, oob: make([]byte, unix.CmsgSpace(timevalLen)+unix.CmsgSpace(auxdataLen))}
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
	// The kernel takes a frame's VLAN tag out of it, and gives it apart.
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_AUXDATA, 1); err != nil {
		return fail("VLAN tags", err)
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
		at, tag := control(s.oob[:oobn])
		n := min(wire, len(buf))
		if tag != nil {
			n, wire = insertTag(buf, n, tag), wire+len(tag)
		}
		return n, wire, at, nil
	}
}

const (
	// timevalLen is a struct timeval's, of 64-bit seconds and microseconds:
	// spawnah is built for amd64 and arm64 only.
	timevalLen = 16
	// auxdataLen is a struct tpacket_auxdata's.
	auxdataLen = 20
	// vlanAt is where a frame's VLAN tag goes, after its two addresses.
	vlanAt = 12
)

// control is when a frame was seen, by the kernel's clock or else now, and
// the VLAN tag the kernel took out of it, if it had one.
func control(oob []byte) (at time.Time, tag []byte) {
	at = time.Now()
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return at, nil
	}
	for _, m := range msgs {
		switch {
		case m.Header.Level == unix.SOL_SOCKET && m.Header.Type == unix.SCM_TIMESTAMP && len(m.Data) >= timevalLen:
			sec := int64(binary.NativeEndian.Uint64(m.Data[0:]))  //nolint:gosec // the kernel's time_t
			usec := int64(binary.NativeEndian.Uint64(m.Data[8:])) //nolint:gosec // under a million
			at = time.Unix(sec, usec*1000)
		case m.Header.Level == unix.SOL_PACKET && m.Header.Type == unix.PACKET_AUXDATA && len(m.Data) >= auxdataLen:
			status := binary.NativeEndian.Uint32(m.Data[0:])
			if status&unix.TP_STATUS_VLAN_VALID == 0 {
				continue
			}
			tpid := uint16(unix.ETH_P_8021Q)
			if status&unix.TP_STATUS_VLAN_TPID_VALID != 0 {
				tpid = binary.NativeEndian.Uint16(m.Data[18:])
			}
			tag = binary.BigEndian.AppendUint16(nil, tpid)
			tag = binary.BigEndian.AppendUint16(tag, binary.NativeEndian.Uint16(m.Data[16:]))
		}
	}
	return at, tag
}

// insertTag puts a VLAN tag back in the frame of n bytes in buf, and returns
// how long what fits of it now is.
func insertTag(buf []byte, n int, tag []byte) int {
	if n < vlanAt || len(buf) < vlanAt+len(tag) {
		return n
	}
	n = min(n+len(tag), len(buf))
	copy(buf[vlanAt+len(tag):n], buf[vlanAt:])
	copy(buf[vlanAt:n], tag)
	return n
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
