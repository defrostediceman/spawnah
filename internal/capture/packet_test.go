// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package capture

import (
	"encoding/binary"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTimestamp(t *testing.T) {
	// A struct cmsghdr and the struct timeval it carries.
	oob := binary.NativeEndian.AppendUint64(nil, uint64(unix.CmsgLen(16)))
	oob = binary.NativeEndian.AppendUint32(oob, unix.SOL_SOCKET)
	oob = binary.NativeEndian.AppendUint32(oob, unix.SCM_TIMESTAMP)
	oob = binary.NativeEndian.AppendUint64(oob, 1700000000)
	oob = binary.NativeEndian.AppendUint64(oob, 123456)
	if got, want := timestamp(oob), time.Unix(1700000000, 123456000); !got.Equal(want) {
		t.Errorf("%v, want %v", got, want)
	}
	for _, none := range [][]byte{nil, oob[:8], append(append([]byte{}, oob[:12]...), make([]byte, 20)...)} {
		if got := timestamp(none); time.Since(got) > time.Minute {
			t.Errorf("%x: %v, want now", none, got)
		}
	}
}
