// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package capture

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// cmsg is a struct cmsghdr and its data.
func cmsg(level, typ uint32, data []byte) []byte {
	b := binary.NativeEndian.AppendUint64(nil, uint64(unix.CmsgLen(len(data))))
	b = binary.NativeEndian.AppendUint32(b, level)
	b = binary.NativeEndian.AppendUint32(b, typ)
	b = append(b, data...)
	return append(b, make([]byte, unix.CmsgSpace(len(data))-len(b))...)
}

func TestControl(t *testing.T) {
	stamp := binary.NativeEndian.AppendUint64(nil, 1700000000)
	stamp = cmsg(unix.SOL_SOCKET, unix.SCM_TIMESTAMP, binary.NativeEndian.AppendUint64(stamp, 123456))
	aux := func(status uint32, tci, tpid uint16) []byte {
		b := binary.NativeEndian.AppendUint32(nil, status)
		b = append(b, make([]byte, 12)...) // tp_len, tp_snaplen, tp_mac & tp_net
		b = binary.NativeEndian.AppendUint16(b, tci)
		return cmsg(unix.SOL_PACKET, unix.PACKET_AUXDATA, binary.NativeEndian.AppendUint16(b, tpid))
	}
	const valid, tpidValid = unix.TP_STATUS_VLAN_VALID, unix.TP_STATUS_VLAN_TPID_VALID
	for _, c := range []struct {
		name string
		oob  []byte
		now  bool
		tag  []byte
	}{
		{"nothing", nil, true, nil},
		{"cut short", stamp[:8], true, nil},
		{"short data", cmsg(unix.SOL_SOCKET, unix.SCM_TIMESTAMP, make([]byte, 8)), true, nil},
		{"time", stamp, false, nil},
		{"no tag", append(bytes.Clone(stamp), aux(0, 42, 0x8100)...), false, nil},
		{"tag", append(bytes.Clone(stamp), aux(valid|tpidValid, 0x602a, 0x8100)...), false, []byte{0x81, 0x00, 0x60, 0x2a}},
		{"service tag", append(bytes.Clone(stamp), aux(valid|tpidValid, 42, 0x88a8)...), false, []byte{0x88, 0xa8, 0, 42}},
		{"tag first, of no type", append(aux(valid, 42, 0), stamp...), false, []byte{0x81, 0x00, 0, 42}},
	} {
		at, tag := control(c.oob)
		if !bytes.Equal(tag, c.tag) {
			t.Errorf("%s: tag %x, want %x", c.name, tag, c.tag)
		}
		if c.now != (time.Since(at) < time.Minute) || !c.now && !at.Equal(time.Unix(1700000000, 123456000)) {
			t.Errorf("%s: at %v", c.name, at)
		}
	}
}

func TestInsertTag(t *testing.T) {
	tag := []byte("TTTT")
	for _, c := range []struct {
		frame string
		room  int
		want  string
	}{
		{"ddddddsssssseepayload", 64, "ddddddssssssTTTTeepayload"},
		{"ddddddsssssseepayload", 22, "ddddddssssssTTTTeepayl"},
		{"ddddddsssssseepayload", 21, "ddddddssssssTTTTeepay"},
		{"ddddddssssss", 14, "ddddddssssss"},
		{"short", 64, "short"},
	} {
		buf := make([]byte, c.room)
		n := insertTag(buf, copy(buf, c.frame), tag)
		if got := string(buf[:n]); got != c.want {
			t.Errorf("%q in %d: %q, want %q", c.frame, c.room, got, c.want)
		}
	}
}
