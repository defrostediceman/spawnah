// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package ctnet

import "testing"

func TestParseLink(t *testing.T) {
	for _, s := range []string{
		"kind=network,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01",
		"kind=network,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01,ip=10.0.0.5",
		"kind=switch,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01",
		"kind=bridge,tap=vt-2,bridge=br0,mac=02:00:00:00:00:02,address=192.168.1.5/24,gateway=192.168.1.1",
		"kind=macvlan,parent=eno1,mac=02:00:00:00:00:03,address=192.168.1.6/24",
		"kind=ipvlan,parent=eno1,address=192.168.1.7/24",
		"kind=interface,parent=enp5s0,address=10.1.0.2/16,gateway=10.1.0.1",
	} {
		l, err := ParseLink(s)
		if err != nil || l.String() != s {
			t.Errorf("%q: %+v, %v", s, l, err)
		}
	}
	for _, s := range []string{
		"",
		"kind=network,tap=vt-1,bridge=sp-1",
		"kind=network,tap=vt-1,bridge=sp-1,mac=nomac",
		"kind=network,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01,ip=x",
		"kind=bridge,tap=vt-2,bridge=br0,mac=02:00:00:00:00:02",
		"kind=switch,tap=vt-1,bridge=sp-1,mac=02:00:00:00:00:01,ip=10.0.0.5",
		"kind=ipvlan,parent=eno1",
		"kind=tunnel,parent=eno1,address=10.0.0.1/24",
		"kind=ipvlan,parent=eno1,address=10.0.0.1/24,colour=red",
	} {
		if _, err := ParseLink(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
	if (Link{Kind: KindInterface, Parent: "enp5s0"}).Name(3) != "enp5s0" || (Link{Kind: KindMacvlan}).Name(3) != "eth3" {
		t.Error("names")
	}
}

func TestHostNICHeld(t *testing.T) {
	if why := HostNICHeld("spawnah-no-such-nic"); why != "" {
		t.Errorf("a missing NIC is held: %q", why)
	}
	// lo is never a bridge port and never the default route.
	if why := HostNICHeld("lo"); why != "" {
		t.Errorf("lo: %q", why)
	}
}
