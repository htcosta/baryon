// Package network gives instances addresses and names: a persisted address pool, a DHCPv4
// server that only answers for instances baryon knows, and a DNS server for their names.
// Plumbing on the host (bridges, taps, NAT) lives in the same package but behind Host.
package network

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/fsutil"
)

var (
	// ErrExhausted means every address of the subnet is taken.
	ErrExhausted = errors.New("no free address left in the network")
	// ErrConflict means a MAC address is already leased to another instance.
	ErrConflict = errors.New("mac address is already in use by another instance")
)

// Lease is the address an instance holds on a network.
type Lease struct {
	Name string     `json:"name"`
	MAC  string     `json:"mac"`
	Addr netip.Addr `json:"addr"`
}

// Pool hands out the host addresses of an IPv4 subnet and remembers who has which. The first
// host address is the gateway and belongs to the host; the broadcast address is never handed out.
// Leases are kept until the instance is deleted: an instance keeps its address across restarts.
type Pool struct {
	prefix  netip.Prefix
	gateway netip.Addr
	path    string // leases file; empty keeps the pool in memory only

	mu     sync.Mutex
	leases map[string]Lease // by instance name
}

type leaseFile struct {
	Leases []leaseEntry `yaml:"leases"`
}

type leaseEntry struct {
	Name    string `yaml:"name"`
	MAC     string `yaml:"mac"`
	Address string `yaml:"address"`
}

// OpenPool opens the pool for subnet, loading leases from path when the file exists.
// path may be empty for a pool that is not persisted.
func OpenPool(subnet netip.Prefix, path string) (*Pool, error) {
	if !subnet.Addr().Is4() || subnet.Bits() > 29 || subnet != subnet.Masked() {
		return nil, fmt.Errorf("subnet %s must be a masked IPv4 prefix of at least /29", subnet)
	}
	p := &Pool{prefix: subnet, gateway: subnet.Addr().Next(), path: path, leases: map[string]Lease{}}
	if path == "" {
		return p, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	var f leaseFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, e := range f.Leases {
		a, err := netip.ParseAddr(e.Address)
		if err != nil || !p.usable(a) {
			return nil, fmt.Errorf("%s: lease %q has address %q outside %s", path, e.Name, e.Address, subnet)
		}
		if _, dup := p.leases[e.Name]; dup {
			return nil, fmt.Errorf("%s: lease %q appears twice", path, e.Name)
		}
		p.leases[e.Name] = Lease{Name: e.Name, MAC: e.MAC, Addr: a}
	}
	return p, nil
}

// Prefix returns the subnet.
func (p *Pool) Prefix() netip.Prefix { return p.prefix }

// Gateway returns the host's own address on the network.
func (p *Pool) Gateway() netip.Addr { return p.gateway }

// usable reports whether a can be given to an instance.
func (p *Pool) usable(a netip.Addr) bool {
	return p.prefix.Contains(a) && a != p.prefix.Addr() && a != p.gateway && a != broadcast(p.prefix)
}

// broadcast returns the last address of prefix.
func broadcast(prefix netip.Prefix) netip.Addr {
	b := prefix.Addr().As4()
	host := 32 - prefix.Bits()
	for i := 3; i >= 0 && host > 0; i-- {
		n := min(host, 8)
		b[i] |= byte(1<<n - 1)
		host -= n
	}
	return netip.AddrFrom4(b)
}

// Allocate returns the lease of name, creating it with the lowest free address when the instance
// has none. Asking again returns the same address; the MAC is updated if it changed.
func (p *Pool) Allocate(name, mac string) (Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, l := range p.leases {
		if l.MAC == mac && l.Name != name {
			return Lease{}, fmt.Errorf("%w: %s (held by %s)", ErrConflict, mac, l.Name)
		}
	}
	if l, ok := p.leases[name]; ok {
		if l.MAC == mac {
			return l, nil
		}
		l.MAC = mac
		return l, p.commit(l)
	}

	taken := make(map[netip.Addr]bool, len(p.leases))
	for _, l := range p.leases {
		taken[l.Addr] = true
	}
	for a := p.gateway.Next(); p.prefix.Contains(a); a = a.Next() {
		if p.usable(a) && !taken[a] {
			l := Lease{Name: name, MAC: mac, Addr: a}
			return l, p.commit(l)
		}
	}
	return Lease{}, fmt.Errorf("%w: %s", ErrExhausted, p.prefix)
}

// commit stores l and saves the pool; on a failed save the change is undone.
func (p *Pool) commit(l Lease) error {
	old, had := p.leases[l.Name]
	p.leases[l.Name] = l
	if err := p.save(); err != nil {
		if had {
			p.leases[l.Name] = old
		} else {
			delete(p.leases, l.Name)
		}
		return err
	}
	return nil
}

// Release frees the address of name. Releasing an unknown name is not an error.
func (p *Pool) Release(name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	old, ok := p.leases[name]
	if !ok {
		return nil
	}
	delete(p.leases, name)
	if err := p.save(); err != nil {
		p.leases[name] = old
		return err
	}
	return nil
}

// ByMAC returns the lease held by a MAC address.
func (p *Pool) ByMAC(mac string) (Lease, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.leases {
		if l.MAC == mac {
			return l, true
		}
	}
	return Lease{}, false
}

// ByName returns the lease of an instance.
func (p *Pool) ByName(name string) (Lease, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.leases[name]
	return l, ok
}

// ByAddr returns the lease that owns an address.
func (p *Pool) ByAddr(a netip.Addr) (Lease, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.leases {
		if l.Addr == a {
			return l, true
		}
	}
	return Lease{}, false
}

// Leases returns all leases ordered by address.
func (p *Pool) Leases() []Lease {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sorted()
}

// sorted returns the leases ordered by address; the caller holds p.mu.
func (p *Pool) sorted() []Lease {
	out := make([]Lease, 0, len(p.leases))
	for _, l := range p.leases {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr.Less(out[j].Addr) })
	return out
}

// save writes the leases; the caller holds p.mu.
func (p *Pool) save() error {
	if p.path == "" {
		return nil
	}
	var f leaseFile
	for _, l := range p.sorted() {
		f.Leases = append(f.Leases, leaseEntry{Name: l.Name, MAC: l.MAC, Address: l.Addr.String()})
	}
	data, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p.path, data, 0o640)
}
