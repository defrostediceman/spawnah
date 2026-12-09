// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// LeaseTime is how long an address is handed out for.
const LeaseTime = time.Hour

// offerTime is how long an offered address is held for a client that has not
// yet asked for it.
const offerTime = time.Minute

// declined prefixes the key of an address a client reported as already in
// use on the network.
const declined = "declined "

var leaseHostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// cleanHostname keeps a client's name only if it is a plain hostname label:
// the name is the guest's to choose, and it is logged and stored.
func cleanHostname(name string) string {
	if leaseHostnameRe.MatchString(name) {
		return name
	}
	return ""
}

type Lease struct {
	MAC      string     `json:"mac"`
	IP       netip.Addr `json:"ip"`
	Hostname string     `json:"hostname,omitempty"`
	Expires  time.Time  `json:"expires"`
}

type offer struct {
	ip      netip.Addr
	expires time.Time
}

// Pool hands out the addresses of one subnet, keyed by client MAC, and keeps
// the leases in a file so they survive a restart.
type Pool struct {
	mu      sync.Mutex
	subnet  netip.Prefix
	gateway netip.Addr
	path    string
	now     func() time.Time
	logf    func(format string, args ...any)
	leases  map[string]Lease // by MAC
	offers  map[string]offer // by MAC; never stored
	// live is the MACs whose port is still up. An expired lease of one is
	// not handed to anyone else: a container keeps its address without
	// asking again, for as long as it runs.
	live map[string]bool

	reserved    func() (map[string]netip.Addr, error)
	fixed       map[string]netip.Addr
	fixedByIP   map[netip.Addr]string
	fixedLoaded time.Time
	fixedErr    string
}

func (p *Pool) addresses() (leased, reserved map[string]netip.Addr) {
	p.mu.Lock()
	defer p.mu.Unlock()
	leased, reserved = map[string]netip.Addr{}, map[string]netip.Addr{}
	for mac, l := range p.leases {
		if _, quarantined := strings.CutPrefix(mac, "declined "); !quarantined {
			leased[mac] = l.IP
		}
	}
	fixed, _ := p.reservations()
	for mac, ip := range fixed {
		reserved[mac] = ip
	}
	return leased, reserved
}

// reservedFor caches the reservations, so a guest's packets cannot cause a read
// of the host's units each time.
const reservedFor = 2 * time.Second

func (p *Pool) reservations() (byMAC map[string]netip.Addr, byIP map[netip.Addr]string) {
	if p.reserved == nil {
		return nil, nil
	}
	if p.fixed != nil && p.now().Sub(p.fixedLoaded) < reservedFor {
		return p.fixed, p.fixedByIP
	}
	p.fixedLoaded = p.now()
	list, err := p.reserved()
	if err != nil {
		// The last good list stays: dropping reservations would hand a
		// fixed address to whoever asked next.
		if err.Error() != p.fixedErr {
			p.fixedErr = err.Error()
			p.logf("dhcp: reserved addresses not read, keeping the last list: %v", err)
		}
		return p.fixed, p.fixedByIP
	}
	p.fixedErr = ""
	p.fixed, p.fixedByIP = map[string]netip.Addr{}, map[netip.Addr]string{}
	for mac, ip := range list {
		if p.usable(ip) {
			p.fixed[mac] = ip
			p.fixedByIP[ip] = mac
		}
	}
	return p.fixed, p.fixedByIP
}

// NewPool loads the leases stored at path, if any.
func NewPool(subnet netip.Prefix, path string, logf func(format string, args ...any)) (*Pool, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	p := &Pool{
		subnet:  subnet.Masked(),
		gateway: subnet.Masked().Addr().Next(),
		path:    path,
		now:     time.Now,
		logf:    logf,
		leases:  map[string]Lease{},
		offers:  map[string]offer{},
	}
	stored, err := ReadLeases(path)
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax), errors.As(err, &mismatch), errors.Is(err, io.ErrUnexpectedEOF):
		logf("dhcp: starting with no leases: %v", err)
	case err != nil:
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

// setLive replaces the MACs whose port is still up.
func (p *Pool) setLive(macs map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live = macs
}

func (p *Pool) usable(ip netip.Addr) bool {
	if !ip.Is4() || !p.subnet.Contains(ip) || ip == p.subnet.Addr() || ip == p.gateway {
		return false
	}
	return p.subnet.Contains(ip.Next()) // the broadcast address has no successor in the subnet
}

// Offer returns mac's reserved, held or offered address, else a free one, else
// an expired one.
func (p *Pool) Offer(mac string) (ip netip.Addr, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	fixed, fixedByIP := p.reservations()
	if ip, ok := fixed[mac]; ok {
		return ip, !p.inUseElsewhere(ip)
	}
	if l, held := p.leases[mac]; held {
		if _, kept := fixedByIP[l.IP]; !kept {
			return l.IP, true
		}
		delete(p.leases, mac) // its address is now reserved for another client
		p.save()
	}
	taken := map[netip.Addr]string{}
	for m, l := range p.leases {
		taken[l.IP] = m
	}
	offered := map[netip.Addr]bool{}
	for m, o := range p.offers {
		// Lapsed, or made before the address was reserved for another.
		if _, kept := fixedByIP[o.ip]; kept || o.expires.Before(now) {
			delete(p.offers, m)
			continue
		}
		if m == mac {
			return o.ip, true
		}
		offered[o.ip] = true
	}
	var expired netip.Addr
	for ip := p.gateway.Next(); p.usable(ip); ip = ip.Next() {
		if _, kept := fixedByIP[ip]; kept || offered[ip] {
			continue
		}
		owner, used := taken[ip]
		if !used {
			p.offers[mac] = offer{ip: ip, expires: now.Add(offerTime)}
			return ip, true
		}
		if !expired.IsValid() && p.leases[owner].Expires.Before(now) && !p.live[owner] {
			expired = ip
		}
	}
	if expired.IsValid() {
		delete(p.leases, taken[expired])
		p.offers[mac] = offer{ip: expired, expires: now.Add(offerTime)}
		return expired, true
	}
	return netip.Addr{}, false
}

// Request makes or renews mac's lease on want, if want is the address
// reserved for mac, or mac has no reservation and holds or was offered want.
func (p *Pool) Request(mac string, want netip.Addr, hostname string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	fixed, fixedByIP := p.reservations()
	if ip, ok := fixed[mac]; ok {
		if ip != want || p.inUseElsewhere(ip) {
			return false
		}
		// Whoever held the address before it was reserved loses it.
		for m, l := range p.leases {
			if l.IP == want && m != mac {
				delete(p.leases, m)
			}
		}
	} else if owner, kept := fixedByIP[want]; kept && owner != mac {
		delete(p.leases, mac)
		delete(p.offers, mac)
		p.save()
		return false
	} else if l, held := p.leases[mac]; held {
		if l.IP != want {
			return false
		}
	} else if o, ok := p.offers[mac]; !ok || o.ip != want || o.expires.Before(p.now()) {
		return false
	}
	delete(p.offers, mac)
	if hostname == "" {
		hostname = p.leases[mac].Hostname
	}
	p.leases[mac] = Lease{MAC: mac, IP: want, Hostname: hostname, Expires: p.now().Add(LeaseTime)}
	p.save()
	return true
}

// Release ends mac's lease on ip.
func (p *Pool) Release(mac string, ip netip.Addr) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if l, held := p.leases[mac]; held && l.IP == ip {
		l.Expires = p.now()
		p.leases[mac] = l
		p.save()
	}
}

// Decline takes ip away from mac, which found it already in use on the
// network, and keeps it out of the pool for a lease time.
func (p *Pool) Decline(mac string, ip netip.Addr) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if l, held := p.leases[mac]; held && l.IP == ip {
		delete(p.leases, mac)
		key := declined + ip.String()
		p.leases[key] = Lease{MAC: key, IP: ip, Expires: p.now().Add(LeaseTime)}
		p.save()
	}
}

func (p *Pool) inUseElsewhere(ip netip.Addr) bool {
	l, ok := p.leases[declined+ip.String()]
	return ok && l.Expires.After(p.now())
}

func (p *Pool) save() {
	if p.path == "" {
		return
	}
	if err := p.write(); err != nil {
		p.logf("dhcp: leases not saved: %v", err)
	}
}

func (p *Pool) write() error {
	leases := make([]Lease, 0, len(p.leases))
	for _, l := range p.leases {
		leases = append(leases, l)
	}
	sort.Slice(leases, func(i, j int) bool { return leases[i].IP.Less(leases[j].IP) })
	data, err := json.MarshalIndent(leases, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o750); err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// Synced before the rename: a lease file cut short by a power loss
	// would otherwise replace a good one.
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, p.path)
}
