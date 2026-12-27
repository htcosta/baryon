package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/htcosta/baryon/internal/config"
)

// UserNetwork is the name of QEMU's built-in user-mode networking. It needs no privileges and
// no setup, but instances on it cannot reach each other.
const UserNetwork = "user"

// DefaultNetwork is the network an instance joins when it does not say otherwise.
const DefaultNetwork = "default"

var (
	// ErrNoNetwork means the named network is not configured.
	ErrNoNetwork = errors.New("no such network")
	// ErrUnavailable means the network is configured but could not be brought up.
	ErrUnavailable = errors.New("network is unavailable")
)

// Attachment is what an instance needs to join a network.
type Attachment struct {
	Network string
	Tap     string     // host tap device for QEMU to open
	Addr    netip.Addr // the instance's address; invalid on bridged networks, where the host network assigns it
}

// Status describes one network for display.
type Status struct {
	Name    string  `json:"name"`
	Mode    string  `json:"mode"`
	Bridge  string  `json:"bridge"`
	Subnet  string  `json:"subnet,omitempty"`
	Gateway string  `json:"gateway,omitempty"`
	Domain  string  `json:"domain,omitempty"`
	Up      bool    `json:"up"`
	Error   string  `json:"error,omitempty"` // why it is not up
	Leases  []Lease `json:"leases,omitempty"`
}

// Config configures Networks.
type Config struct {
	Networks map[string]config.Network
	Dir      string // storage root; leases are kept in <Dir>/networks/<name>/leases.yaml
	Host     Host   // default SysHost
	Logf     func(format string, args ...any)

	ResolvConf string // file the upstream resolvers come from; default /etc/resolv.conf

	// Listeners; the defaults bind the real ports on the bridge. Tests replace them.
	ListenDHCP func(iface string) (net.PacketConn, error)
	ListenDNS  func(addr netip.Addr) (net.PacketConn, net.Listener, error)

	// DNSAllow replaces the rule that only the addresses of a network may ask its DNS; tests, which ask from the loopback.
	DNSAllow func(netip.Addr) bool
}

type netState struct {
	name    string
	cfg     config.Network
	pool    *Pool // nat only
	created bool  // baryon made the bridge and removes it again
	dhcp    net.PacketConn
	dns     *DNSServer
	err     error
}

func (n *netState) up() bool { return n.err == nil }

// Networks runs the networks of a host: it brings them up, attaches instances and takes
// them down again.
type Networks struct {
	cfg Config

	// resolvFallbacks are read when ResolvConf lists only loopback addresses: with systemd-resolved or
	// NetworkManager's own resolver, /etc/resolv.conf points at a stub on 127.0.0.x and the real
	// upstreams are in a file of their own. Only used when the configuration does not name a file.
	resolvFallbacks []string

	mu   sync.Mutex
	nets map[string]*netState
}

// New returns Networks for cfg. Nothing is touched on the host until Start.
func New(cfg Config) *Networks {
	if cfg.Host == nil {
		cfg.Host = SysHost{}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	var fallbacks []string
	if cfg.ResolvConf == "" {
		cfg.ResolvConf = "/etc/resolv.conf"
		fallbacks = []string{"/run/systemd/resolve/resolv.conf", "/run/NetworkManager/no-stub-resolv.conf"}
	}
	if cfg.ListenDHCP == nil {
		cfg.ListenDHCP = ListenDHCP
	}
	if cfg.ListenDNS == nil {
		cfg.ListenDNS = ListenDNS
	}
	return &Networks{cfg: cfg, resolvFallbacks: fallbacks, nets: map[string]*netState{}}
}

// Start brings every configured network up. A network that cannot come up (usually because the
// daemon lacks CAP_NET_ADMIN, or a port is taken) is recorded as unavailable with the reason;
// the daemon still runs, and instances on other networks, or on the user network, are not affected.
func (n *Networks) Start() {
	n.mu.Lock()
	defer n.mu.Unlock()

	names := make([]string, 0, len(n.cfg.Networks))
	for name := range n.cfg.Networks {
		names = append(names, name)
	}
	sort.Strings(names)

	var nat []NATRule
	for _, name := range names {
		st := &netState{name: name, cfg: n.cfg.Networks[name]}
		n.nets[name] = st
		if st.err = n.bringUp(st); st.err != nil {
			n.cfg.Logf("network %s: unavailable: %v", name, st.err)
			n.takeDown(st)
			continue
		}
		if st.pool != nil {
			nat = append(nat, NATRule{Subnet: st.pool.Prefix(), Bridge: st.cfg.Bridge, Isolated: st.cfg.Isolated})
		}
		n.cfg.Logf("network %s: up (%s on %s)", name, st.cfg.Mode, st.cfg.Bridge)
	}
	if len(nat) > 0 {
		if err := n.cfg.Host.SetNAT(nat); err != nil {
			for _, st := range n.nets {
				if st.pool != nil && st.up() {
					st.err = fmt.Errorf("nat: %w", err)
					n.cfg.Logf("network %s: unavailable: %v", st.name, st.err)
					n.takeDown(st)
				}
			}
		}
	}
}

func (n *Networks) bringUp(st *netState) error {
	h := n.cfg.Host
	if st.cfg.Mode == config.ModeBridged {
		return h.CheckBridge(st.cfg.Bridge)
	}

	prefix := netip.MustParsePrefix(st.cfg.Subnet)
	dir := filepath.Join(n.cfg.Dir, "networks", st.name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	pool, err := OpenPool(prefix, filepath.Join(dir, "leases.yaml"))
	if err != nil {
		return err
	}
	created, err := h.EnsureBridge(st.cfg.Bridge, netip.PrefixFrom(pool.Gateway(), prefix.Bits()))
	// A bridge baryon made stays baryon's across a daemon that left it in place (Leave): a marker says so.
	marker := filepath.Join(dir, createdMarker)
	if created && err == nil {
		_ = os.WriteFile(marker, nil, 0o640)
	} else if _, serr := os.Stat(marker); serr == nil {
		created = true
	}
	st.created = created
	if err != nil {
		return err
	}
	st.pool = pool

	domain := st.cfg.Domain
	if domain == "" {
		domain = DefaultDomain
	}
	upstream := n.upstream(st)

	udp, tcp, err := n.cfg.ListenDNS(pool.Gateway())
	if err != nil {
		return err
	}
	d := &DNS{Pool: pool, Domain: domain, Upstream: upstream, Logf: n.cfg.Logf, Allow: n.cfg.DNSAllow}
	if st.dns, err = d.Serve(udp, tcp); err != nil {
		udp.Close()
		tcp.Close()
		return err
	}

	if st.dhcp, err = n.cfg.ListenDHCP(st.cfg.Bridge); err != nil {
		return err
	}
	srv := &DHCP{Pool: pool, DNS: pool.Gateway(), Domain: domain, Logf: n.cfg.Logf}
	go func(conn net.PacketConn) {
		if err := srv.Serve(conn); err != nil {
			n.cfg.Logf("network %s: dhcp stopped: %v", st.name, err)
		}
	}(st.dhcp)
	return nil
}

// upstream returns the resolvers other names are forwarded to.
func (n *Networks) upstream(st *netState) []string {
	if len(st.cfg.DNS) > 0 {
		out := make([]string, len(st.cfg.DNS))
		for i, a := range st.cfg.DNS {
			out[i] = net.JoinHostPort(a, "53")
		}
		return out
	}
	data, err := os.ReadFile(n.cfg.ResolvConf)
	if err != nil {
		n.cfg.Logf("network %s: reading %s: %v (other names will not resolve)", st.name, n.cfg.ResolvConf, err)
		return nil
	}
	up := ParseResolvConf(data, st.pool.Gateway())
	for _, f := range n.resolvFallbacks {
		if len(up) > 0 {
			break
		}
		if data, err := os.ReadFile(f); err == nil {
			if up = ParseResolvConf(data, st.pool.Gateway()); len(up) > 0 {
				n.cfg.Logf("network %s: %s lists only a local stub resolver; forwarding to the upstreams in %s", st.name, n.cfg.ResolvConf, f)
			}
		}
	}
	if len(up) == 0 {
		n.cfg.Logf("network %s: %s lists no usable resolver (only loopback?); set dns: on the network", st.name, n.cfg.ResolvConf)
	}
	return up
}

// takeDown stops the services of a network and removes a bridge baryon created. It is safe on a
// network that only came up halfway.
func (n *Networks) takeDown(st *netState) {
	if st.dns != nil {
		st.dns.Close()
		st.dns = nil
	}
	if st.dhcp != nil {
		st.dhcp.Close()
		st.dhcp = nil
	}
	if st.created {
		if err := n.cfg.Host.DeleteBridge(st.cfg.Bridge); err != nil {
			n.cfg.Logf("network %s: removing bridge %s: %v", st.name, st.cfg.Bridge, err)
		}
		st.created = false
		os.Remove(filepath.Join(n.cfg.Dir, "networks", st.name, createdMarker))
	}
}

// createdMarker is the file in a network's directory that records baryon made its bridge.
const createdMarker = "bridge-created"

// Leave stops the DHCP and DNS services but leaves the bridges, taps and NAT rules where they are, for a
// daemon that exits while its guests keep running. The guests keep their addresses and their route out;
// names do not resolve until the next daemon is up, which finds all of it again.
func (n *Networks) Leave() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, st := range n.nets {
		if st.dns != nil {
			st.dns.Close()
			st.dns = nil
		}
		if st.dhcp != nil {
			st.dhcp.Close()
			st.dhcp = nil
		}
	}
}

// Close stops every network and removes the NAT rules and the bridges baryon created.
func (n *Networks) Close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, st := range n.nets {
		n.takeDown(st)
	}
	if err := n.cfg.Host.SetNAT(nil); err != nil {
		n.cfg.Logf("removing nat rules: %v", err)
	}
}

func (n *Networks) get(name string) (*netState, error) {
	st, ok := n.nets[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNoNetwork, name)
	}
	if !st.up() {
		return nil, fmt.Errorf("%w: %s: %v", ErrUnavailable, name, st.err)
	}
	return st, nil
}

// Has reports whether a network is configured (whether or not it is up).
func (n *Networks) Has(name string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.nets[name]
	return ok
}

// Attach connects an instance to a network: it reserves the address (nat) and creates the tap
// device QEMU will open. Calling it again for the same instance returns the same address.
func (n *Networks) Attach(network, instance, mac string) (Attachment, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	st, err := n.get(network)
	if err != nil {
		return Attachment{}, err
	}
	logical := TapName(network, instance)
	att := Attachment{Network: network, Tap: logical}
	if tn, ok := n.cfg.Host.(TapNamer); ok {
		att.Tap = tn.ActualTap(logical)
	}
	if st.pool != nil {
		lease, err := st.pool.Allocate(instance, mac)
		if err != nil {
			return Attachment{}, fmt.Errorf("network %s: %w", network, err)
		}
		att.Addr = lease.Addr
	}
	if err := n.cfg.Host.EnsureTap(logical, st.cfg.Bridge); err != nil {
		return Attachment{}, fmt.Errorf("network %s: %w", network, err)
	}
	return att, nil
}

// ContainerAttachment is what a container needs to be told about a network it joined.
type ContainerAttachment struct {
	Attachment
	Gateway netip.Addr // also its DNS server
	Domain  string     // search domain
}

// AttachContainer connects a running container to a nat network: it reserves the address and joins the
// container's network namespace (reached through pid, a process of the container) to the bridge with a veth
// pair, giving it the address, the default route through the bridge and the network's DNS. It is safe to call
// again for the same container, e.g. after a daemon restart. Only nat networks can do this: on a bridged one
// baryon does not assign addresses.
func (n *Networks) AttachContainer(network, instance, mac string, pid int) (ContainerAttachment, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	st, err := n.get(network)
	if err != nil {
		return ContainerAttachment{}, err
	}
	if st.pool == nil {
		return ContainerAttachment{}, fmt.Errorf("network %s is bridged to the host's network: baryon does not assign addresses there, so a container cannot join it (use a nat network)", network)
	}
	lease, err := st.pool.Allocate(instance, mac)
	if err != nil {
		return ContainerAttachment{}, fmt.Errorf("network %s: %w", network, err)
	}
	link := ContainerLink{
		HostIf: TapName(network, instance), Bridge: st.cfg.Bridge, PID: pid, IfName: "eth0", MAC: mac,
		Addr: netip.PrefixFrom(lease.Addr, st.pool.Prefix().Bits()), Gateway: st.pool.Gateway(),
	}
	if err := n.cfg.Host.EnsureContainerLink(link); err != nil {
		return ContainerAttachment{}, fmt.Errorf("network %s: %w", network, err)
	}
	domain := st.cfg.Domain
	if domain == "" {
		domain = DefaultDomain
	}
	return ContainerAttachment{
		Attachment: Attachment{Network: network, Tap: link.HostIf, Addr: lease.Addr},
		Gateway:    st.pool.Gateway(), Domain: domain,
	}, nil
}

// Resolver returns what a guest of a nat network is told about name resolution: the gateway, which serves
// DNS, and the search domain.
func (n *Networks) Resolver(network string) (gateway netip.Addr, domain string, err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	st, err := n.get(network)
	if err != nil {
		return netip.Addr{}, "", err
	}
	if st.pool == nil {
		return netip.Addr{}, "", fmt.Errorf("network %s is bridged to the host's network: baryon does not serve DNS there", network)
	}
	domain = st.cfg.Domain
	if domain == "" {
		domain = DefaultDomain
	}
	return st.pool.Gateway(), domain, nil
}

// Detach removes the instance's tap device, for when it stops. Its address stays reserved.
func (n *Networks) Detach(network, instance string) {
	if err := n.cfg.Host.DeleteTap(TapName(network, instance)); err != nil {
		n.cfg.Logf("network %s: removing tap of %s: %v", network, instance, err)
	}
}

// Release gives the instance's address back, for when it is deleted.
func (n *Networks) Release(network, instance string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if st, ok := n.nets[network]; ok && st.pool != nil {
		if err := st.pool.Release(instance); err != nil {
			n.cfg.Logf("network %s: releasing address of %s: %v", network, instance, err)
		}
	}
}

// Addr returns the address an instance holds on a network.
func (n *Networks) Addr(network, instance string) (netip.Addr, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	st, ok := n.nets[network]
	if !ok || st.pool == nil {
		return netip.Addr{}, false
	}
	l, ok := st.pool.ByName(instance)
	return l.Addr, ok
}

// Prune releases the addresses of instances that no longer exist, e.g. after the instance
// directory was removed by hand.
func (n *Networks) Prune(exists func(instance string) bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, st := range n.nets {
		if st.pool == nil {
			continue
		}
		for _, l := range st.pool.Leases() {
			if !exists(l.Name) {
				n.cfg.Logf("network %s: releasing %s held by missing instance %s", st.name, l.Addr, l.Name)
				st.pool.Release(l.Name)
			}
		}
	}
}

// Statuses describes every configured network, ordered by name.
func (n *Networks) Statuses() []Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]Status, 0, len(n.nets))
	for _, st := range n.nets {
		s := Status{Name: st.name, Mode: st.cfg.Mode, Bridge: st.cfg.Bridge, Subnet: st.cfg.Subnet, Up: st.up()}
		if st.err != nil {
			s.Error = st.err.Error()
		}
		if st.pool != nil {
			s.Gateway = st.pool.Gateway().String()
			s.Domain = st.cfg.Domain
			if s.Domain == "" {
				s.Domain = DefaultDomain
			}
			s.Leases = st.pool.Leases()
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
