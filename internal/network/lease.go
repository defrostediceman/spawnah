// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// LeaseTime is how long an address is handed out for. A client keeps the same
// address across renewals and, while the pool has room, after expiry too.
const LeaseTime = time.Hour

type Lease struct {
	MAC      string     `json:"mac"`
	IP       netip.Addr `json:"ip"`
	Hostname string     `json:"hostname,omitempty"`
	Expires  time.Time  `json:"expires"`
}

// Pool hands out the addresses of one subnet, keyed by client MAC, and keeps
// them in a file so they survive a restart.
type Pool struct {
	mu      sync.Mutex
	subnet  netip.Prefix
	gateway netip.Addr
	path    string
	now     func() time.Time
	leases  map[string]Lease // by MAC
}

// NewPool loads the leases stored at path, if any. Leases outside subnet (the
// subnet was changed) are dropped.
func NewPool(subnet netip.Prefix, path string) (*Pool, error) {
	p := &Pool{
		subnet:  subnet.Masked(),
		gateway: subnet.Masked().Addr().Next(),
		path:    path,
		now:     time.Now,
		leases:  map[string]Lease{},
	}
	stored, err := ReadLeases(path)
	if err != nil {
		return nil, err
	}
	for _, l := range stored {
		if p.usable(l.IP) {
			p.leases[l.MAC] = l
		}
	}
	return p, nil
}

// ReadLeases returns the leases stored at path; a missing file is no leases.
func ReadLeases(path string) ([]Lease, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var leases []Lease
	if err := json.Unmarshal(data, &leases); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return leases, nil
}

func (p *Pool) Gateway() netip.Addr { return p.gateway }

// usable reports whether ip can be leased: inside the subnet and not the
// network, gateway or broadcast address.
func (p *Pool) usable(ip netip.Addr) bool {
	if !ip.Is4() || !p.subnet.Contains(ip) || ip == p.subnet.Addr() || ip == p.gateway {
		return false
	}
	return p.subnet.Contains(ip.Next()) // the broadcast address has no successor in the subnet
}

// Offer returns the address for mac: the one it already holds, else a free
// one, else one whose lease has expired. ok is false when the pool is full.
func (p *Pool) Offer(mac, hostname string) (ip netip.Addr, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if l, held := p.leases[mac]; held {
		p.grant(mac, l.IP, hostname)
		return l.IP, true
	}
	taken := map[netip.Addr]string{}
	for m, l := range p.leases {
		taken[l.IP] = m
	}
	var expired netip.Addr
	for ip := p.gateway.Next(); p.usable(ip); ip = ip.Next() {
		owner, used := taken[ip]
		if !used {
			p.grant(mac, ip, hostname)
			return ip, true
		}
		if !expired.IsValid() && p.leases[owner].Expires.Before(p.now()) {
			expired = ip
		}
	}
	if expired.IsValid() {
		delete(p.leases, taken[expired])
		p.grant(mac, expired, hostname)
		return expired, true
	}
	return netip.Addr{}, false
}

// Request confirms that mac may use want: it is the address mac was offered or
// already holds.
func (p *Pool) Request(mac string, want netip.Addr, hostname string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	l, held := p.leases[mac]
	if !held || l.IP != want {
		return false
	}
	p.grant(mac, want, hostname)
	return true
}

// Release ends mac's lease. Its address stays reserved for it until the pool
// needs it, so a VM that restarts gets the same address back.
func (p *Pool) Release(mac string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if l, held := p.leases[mac]; held {
		l.Expires = p.now()
		p.leases[mac] = l
		p.save()
	}
}

// grant records the lease and stores the pool. Callers hold p.mu.
func (p *Pool) grant(mac string, ip netip.Addr, hostname string) {
	if hostname == "" {
		hostname = p.leases[mac].Hostname
	}
	p.leases[mac] = Lease{MAC: mac, IP: ip, Hostname: hostname, Expires: p.now().Add(LeaseTime)}
	p.save()
}

// save writes the pool atomically. A failure is not fatal to serving: the
// leases in memory stay authoritative until the next successful write.
func (p *Pool) save() {
	if p.path == "" {
		return
	}
	leases := make([]Lease, 0, len(p.leases))
	for _, l := range p.leases {
		leases = append(leases, l)
	}
	sort.Slice(leases, func(i, j int) bool { return leases[i].IP.Less(leases[j].IP) })
	data, err := json.MarshalIndent(leases, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o750); err != nil {
		return
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p.path)
}
