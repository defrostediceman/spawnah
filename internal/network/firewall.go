// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// Each network owns one nftables table, so its rules can be replaced or
// removed as a unit without touching anyone else's. The approach follows
// podman's netavark: rules of our own in a table of our own, and a word to
// firewalld when it is running.

func tableName(bridge string) string {
	return "spawnah_" + strings.ReplaceAll(bridge, "-", "_")
}

func ifname(name string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return b
}

func matchIf(key expr.MetaKey, op expr.CmpOp, name string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: op, Register: 1, Data: ifname(name)},
	}
}

// applyFirewall installs the network's rules, replacing any it had.
//
//	nat:      masquerade what leaves the subnet by any other interface
//	isolated: drop everything forwarded between the bridge and anything else
func applyFirewall(bridge string, subnet netip.Prefix, nat bool) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)})
	c.FlushTable(t)

	if nat {
		post := c.AddChain(&nftables.Chain{
			Name: "postrouting", Table: t, Type: nftables.ChainTypeNAT,
			Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
		})
		network := subnet.Masked().Addr().As4()
		exprs := []expr.Any{
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			// ip saddr <subnet>
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: net.CIDRMask(subnet.Bits(), 32), Xor: []byte{0, 0, 0, 0}},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: network[:]},
		}
		exprs = append(exprs, matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge)...)
		exprs = append(exprs, &expr.Masq{})
		c.AddRule(&nftables.Rule{Table: t, Chain: post, Exprs: exprs})
	} else {
		fwd := c.AddChain(&nftables.Chain{
			Name: "forward", Table: t, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
		})
		out := append(matchIf(expr.MetaKeyIIFNAME, expr.CmpOpEq, bridge), matchIf(expr.MetaKeyOIFNAME, expr.CmpOpNeq, bridge)...)
		in := append(matchIf(expr.MetaKeyOIFNAME, expr.CmpOpEq, bridge), matchIf(expr.MetaKeyIIFNAME, expr.CmpOpNeq, bridge)...)
		for _, exprs := range [][]expr.Any{out, in} {
			c.AddRule(&nftables.Rule{Table: t, Chain: fwd, Exprs: append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})})
		}
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("nftables table %s: %w", t.Name, err)
	}
	return nil
}

func removeFirewall(bridge string) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	c.DelTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: tableName(bridge)})
	if err := c.Flush(); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("removing nftables table %s: %w", tableName(bridge), err)
	}
	return nil
}

// firewalld keeps its rules in a table of its own, and a packet must pass
// every table, so ours cannot let anything through that firewalld drops. A
// new bridge is in no zone and falls to the default one, which on Fedora
// drops the guests' DHCP requests and forwarded traffic. Binding the bridge
// to the trusted zone is what libvirt's own zone does for its bridges.
// (netavark adds the subnet as a source instead, but a DHCP request comes
// from 0.0.0.0, which no subnet matches.)
const (
	firewalldName = "org.fedoraproject.FirewallD1"
	firewalldPath = "/org/fedoraproject/FirewallD1"
	firewalldZone = "trusted"
)

type firewalld struct {
	conn *dbus.Conn
}

// connectFirewalld returns nil, nil when there is no system bus to ask.
func connectFirewalld() (*firewalld, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, nil //nolint:nilerr // no bus means no firewalld
	}
	return &firewalld{conn: conn}, nil
}

func (f *firewalld) close() {
	if f != nil {
		_ = f.conn.Close()
	}
}

func (f *firewalld) running() bool {
	var has bool
	err := f.conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, firewalldName).Store(&has)
	return err == nil && has
}

// trust binds the bridge to the trusted zone in firewalld's runtime
// configuration. It does nothing when firewalld is not running.
func (f *firewalld) trust(bridge string) error {
	if f == nil || !f.running() {
		return nil
	}
	call := f.conn.Object(firewalldName, firewalldPath).
		Call(firewalldName+".zone.changeZoneOfInterface", 0, firewalldZone, bridge)
	if call.Err != nil {
		return fmt.Errorf("firewalld: putting %s in the %s zone: %w", bridge, firewalldZone, call.Err)
	}
	return nil
}

func (f *firewalld) untrust(bridge string) {
	if f == nil || !f.running() {
		return
	}
	f.conn.Object(firewalldName, firewalldPath).
		Call(firewalldName+".zone.removeInterface", 0, firewalldZone, bridge)
}

// changes delivers a value whenever firewalld reloads or (re)starts, both of
// which forget runtime zone bindings.
func (f *firewalld) changes() (<-chan *dbus.Signal, error) {
	if f == nil {
		return nil, nil
	}
	if err := f.conn.AddMatchSignal(
		dbus.WithMatchInterface(firewalldName), dbus.WithMatchMember("Reloaded"),
	); err != nil {
		return nil, err
	}
	if err := f.conn.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, firewalldName),
	); err != nil {
		return nil, err
	}
	ch := make(chan *dbus.Signal, 8)
	f.conn.Signal(ch)
	return ch, nil
}
