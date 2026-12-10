// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package capture

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// A frame between two guests, to a MAC that is not the host's, is seen on
// the bridge: what a capture of a switch is for.
func TestE2ECapture(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root")
	}
	const (
		bridge = "sp-cape2e"
		port   = "sp-cape2e-p" // the bridge's side, like a tap
		guest  = "sp-cape2e-g"
	)
	for _, name := range []string{bridge, port} {
		if l, err := netlink.LinkByName(name); err == nil {
			_ = netlink.LinkDel(l)
		}
	}
	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: bridge}}
	if err := netlink.LinkAdd(br); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = netlink.LinkDel(br) }()
	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: port, MasterIndex: 0}, PeerName: guest}
	if err := netlink.LinkAdd(veth); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = netlink.LinkDel(veth) }()
	for _, name := range []string{port, guest, bridge} {
		l, err := netlink.LinkByName(name)
		if err != nil {
			t.Fatal(err)
		}
		if name == port {
			if err := netlink.LinkSetMaster(l, br); err != nil {
				t.Fatal(err)
			}
		}
		if err := netlink.LinkSetUp(l); err != nil {
			t.Fatal(err)
		}
	}

	src, err := Open(bridge)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	// A frame from one guest to another: neither MAC is the bridge's.
	payload := []byte("spawnah capture e2e")
	frame := append([]byte{0x52, 0x54, 0x00, 0xaa, 0xbb, 0x02, 0x52, 0x54, 0x00, 0xaa, 0xbb, 0x01, 0x88, 0xb5}, payload...)
	// And one on VLAN 42, as between routers that trunk over a switch.
	tagged := append(append(append([]byte{}, frame[:12]...), 0x81, 0x00, 0x00, 0x2a), frame[12:]...)
	gi, err := net.InterfaceByName(guest)
	if err != nil {
		t.Fatal(err)
	}
	send, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(send)
	go func() {
		for range 20 {
			for _, f := range [][]byte{frame, tagged} {
				_ = unix.Sendto(send, f, 0, &unix.SockaddrLinklayer{Ifindex: gi.Index, Halen: 6})
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	var out bytes.Buffer
	st, err := Stream(context.Background(), src, &out, Limits{Snaplen: 64, Duration: 2 * time.Second, Bytes: 1 << 20}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out.Bytes(), frame) {
		t.Errorf("the frame between guests was not captured: %+v", st)
	}
	// Its length on the wire, which the record ends with, has its tag.
	if !bytes.Contains(out.Bytes(), append(binary.LittleEndian.AppendUint32(nil, uint32(len(tagged))), tagged...)) {
		t.Errorf("the frame on a VLAN was not captured whole: %+v", st)
	}
	t.Logf("%+v", st)

	// Closing the source leaves the bridge as it was.
	_ = src.Close()
	l, err := netlink.LinkByName(bridge)
	if err != nil {
		t.Fatal(err)
	}
	if l.Attrs().Promisc != 0 {
		t.Error("the bridge is still promiscuous")
	}
}
