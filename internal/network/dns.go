package network

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// DefaultDomain is the search domain of a network that does not set its own. "internal" is
// reserved for private use (ICANN, 2024), so it never collides with a public name.
const DefaultDomain = "baryon.internal"

const (
	dnsTTL          = 30 // short, so a deleted instance disappears quickly
	upstreamTimeout = 3 * time.Second
	gatewayName     = "gateway" // the host's own address on the network
)

// DNS answers for the names of a network's instances and forwards everything else to the
// host's resolvers. It is meant to listen on the bridge address only: it is not an open resolver.
type DNS struct {
	Pool     *Pool
	Domain   string   // e.g. baryon.internal, without trailing dot
	Upstream []string // host:port of the resolvers to forward to; none means other names are refused
	Logf     func(format string, args ...any)

	// Allow says which source addresses are answered; nil means the addresses of the network. A query from anywhere else
	// (the server listens on the bridge address, which a routed packet can reach) is refused, so this is never an open
	// resolver, and the host's resolvers are not reachable through it from outside.
	Allow func(netip.Addr) bool

	mu        sync.Mutex
	forwards  int            // upstream lookups in flight
	perSource map[string]int // ... and per source address
	limiter   *logLimiter
}

// Forwarding asks another server and waits for it for seconds, so the number of lookups in flight is bounded: a guest that
// sends queries faster than they are answered cannot pile up goroutines, sockets and time without limit, nor use up the
// share of the other guests.
const (
	maxForwards          = 64
	maxForwardsPerSource = 16
)

func (d *DNS) logf(format string, args ...any) {
	d.mu.Lock()
	if d.limiter == nil {
		d.limiter = newLogLimiter(d.Logf)
	}
	l := d.limiter
	d.mu.Unlock()
	l.printf(format, args...)
}

func (d *DNS) allowed(a netip.Addr) bool {
	if d.Allow != nil {
		return d.Allow(a)
	}
	return d.Pool.Prefix().Contains(a.Unmap())
}

// sourceOf is the address a query came from.
func sourceOf(a net.Addr) (netip.Addr, bool) {
	switch v := a.(type) {
	case *net.UDPAddr:
		ip, ok := netip.AddrFromSlice(v.IP)
		return ip.Unmap(), ok
	case *net.TCPAddr:
		ip, ok := netip.AddrFromSlice(v.IP)
		return ip.Unmap(), ok
	}
	return netip.Addr{}, false
}

// enter and leave count a lookup in flight, for the source it came from; enter says no when a limit is reached.
func (d *DNS) enter(src string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.forwards >= maxForwards || d.perSource[src] >= maxForwardsPerSource {
		return false
	}
	if d.perSource == nil {
		d.perSource = map[string]int{}
	}
	d.forwards++
	d.perSource[src]++
	return true
}

func (d *DNS) leave(src string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forwards--
	if d.perSource[src]--; d.perSource[src] <= 0 {
		delete(d.perSource, src)
	}
}

func (d *DNS) zone() string { return dns.Fqdn(strings.ToLower(d.Domain)) }

// ServeDNS implements dns.Handler.
func (d *DNS) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	src, ok := sourceOf(w.RemoteAddr())
	if !ok || !d.allowed(src) {
		d.logf("dns: refusing a query from %s: not an address of this network", w.RemoteAddr())
		_ = w.WriteMsg(new(dns.Msg).SetRcode(req, dns.RcodeRefused))
		return
	}
	resp := d.answer(req, src.String())
	if err := w.WriteMsg(resp); err != nil {
		d.logf("dns: writing reply: %v", err)
	}
}

func (d *DNS) answer(req *dns.Msg, src string) *dns.Msg {
	resp := new(dns.Msg)
	if req.Opcode != dns.OpcodeQuery {
		return resp.SetRcode(req, dns.RcodeNotImplemented)
	}
	if len(req.Question) != 1 {
		return resp.SetRcode(req, dns.RcodeFormatError)
	}
	q := req.Question[0]
	name := strings.ToLower(q.Name)

	switch {
	case name == d.zone() || strings.HasSuffix(name, "."+d.zone()):
		return d.local(req, q, name)
	case q.Qtype == dns.TypePTR && d.ownsReverse(name):
		return d.reverse(req, q, name)
	}
	return d.forward(req, src)
}

// local answers a name below the domain; the zone is ours, so unknown names are NXDOMAIN.
func (d *DNS) local(req *dns.Msg, q dns.Question, name string) *dns.Msg {
	resp := new(dns.Msg)
	resp.SetReply(req)
	resp.Authoritative = true

	host := strings.TrimSuffix(strings.TrimSuffix(name, d.zone()), ".")
	var addr netip.Addr
	var found bool
	switch {
	case host == "":
		found = true // the apex exists but holds no addresses
	case host == gatewayName:
		addr, found = d.Pool.Gateway(), true
	case !strings.Contains(host, "."):
		if l, ok := d.Pool.ByName(host); ok {
			addr, found = l.Addr, true
		}
	}
	if !found {
		resp.Rcode = dns.RcodeNameError
	} else if q.Qtype == dns.TypeA && addr.IsValid() {
		resp.Answer = append(resp.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: dnsTTL},
			A:   addr.AsSlice(),
		})
	}
	if len(resp.Answer) == 0 {
		resp.Ns = append(resp.Ns, d.soa())
	}
	return resp
}

func (d *DNS) soa() dns.RR {
	return &dns.SOA{
		Hdr: dns.RR_Header{Name: d.zone(), Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: dnsTTL},
		Ns:  gatewayName + "." + d.zone(), Mbox: "hostmaster." + d.zone(),
		Serial: 1, Refresh: 3600, Retry: 600, Expire: 86400, Minttl: dnsTTL,
	}
}

// ownsReverse reports whether name is the reverse name of an address of this network.
func (d *DNS) ownsReverse(name string) bool {
	a, ok := parseReverse(name)
	return ok && d.Pool.Prefix().Contains(a)
}

// parseReverse turns 4.3.2.1.in-addr.arpa. into 1.2.3.4.
func parseReverse(name string) (netip.Addr, bool) {
	rest, ok := strings.CutSuffix(name, ".in-addr.arpa.")
	if !ok {
		return netip.Addr{}, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 4 {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(parts[3] + "." + parts[2] + "." + parts[1] + "." + parts[0])
	return a, err == nil
}

func (d *DNS) reverse(req *dns.Msg, q dns.Question, name string) *dns.Msg {
	resp := new(dns.Msg)
	resp.SetReply(req)
	resp.Authoritative = true
	a, _ := parseReverse(name)
	target := ""
	if a == d.Pool.Gateway() {
		target = gatewayName
	} else if l, ok := d.Pool.ByAddr(a); ok {
		target = l.Name
	}
	if target == "" {
		resp.Rcode = dns.RcodeNameError
		return resp
	}
	resp.Answer = append(resp.Answer, &dns.PTR{
		Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: dnsTTL},
		Ptr: target + "." + d.zone(),
	})
	return resp
}

// forward asks the host's resolvers, in order, until one answers.
func (d *DNS) forward(req *dns.Msg, src string) *dns.Msg {
	if len(d.Upstream) == 0 {
		return new(dns.Msg).SetRcode(req, dns.RcodeRefused)
	}
	if !d.enter(src) {
		d.logf("dns: too many lookups in flight (%s): answering SERVFAIL", src)
		return new(dns.Msg).SetRcode(req, dns.RcodeServerFailure)
	}
	defer d.leave(src)
	for _, up := range d.Upstream {
		c := &dns.Client{Timeout: upstreamTimeout}
		resp, _, err := c.Exchange(req, up)
		if err == nil && resp.Truncated {
			c.Net = "tcp"
			resp, _, err = c.Exchange(req, up)
		}
		if err != nil {
			d.logf("dns: upstream %s: %v", up, err)
			continue
		}
		return resp
	}
	return new(dns.Msg).SetRcode(req, dns.RcodeServerFailure)
}

// DNSServer is a running DNS listener on UDP and TCP.
type DNSServer struct{ servers []*dns.Server }

// Serve answers on udp and tcp until Close. It returns once both are accepting.
func (d *DNS) Serve(udp net.PacketConn, tcp net.Listener) (*DNSServer, error) {
	s := &DNSServer{}
	errc := make(chan error, 2)
	started := make(chan struct{}, 2)
	for _, srv := range []*dns.Server{
		{PacketConn: udp, Handler: d, NotifyStartedFunc: func() { started <- struct{}{} }},
		{Listener: tcp, Handler: d, NotifyStartedFunc: func() { started <- struct{}{} }},
	} {
		s.servers = append(s.servers, srv)
		go func() { errc <- srv.ActivateAndServe() }()
	}
	for range s.servers {
		select {
		case <-started:
		case err := <-errc:
			s.Close()
			return nil, fmt.Errorf("start dns: %w", err)
		}
	}
	return s, nil
}

// Close stops the listeners.
func (s *DNSServer) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, srv := range s.servers {
		_ = srv.ShutdownContext(ctx)
	}
}

// ListenDNS opens UDP and TCP port 53 on addr (the bridge's address, never a wildcard).
func ListenDNS(addr netip.Addr) (net.PacketConn, net.Listener, error) {
	hp := net.JoinHostPort(addr.String(), "53")
	udp, err := net.ListenPacket("udp4", hp)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for dns on %s: %w", hp, err)
	}
	tcp, err := net.Listen("tcp4", hp)
	if err != nil {
		udp.Close()
		return nil, nil, fmt.Errorf("listen for dns on %s: %w", hp, err)
	}
	return udp, tcp, nil
}

// ParseResolvConf returns the nameservers of a resolv.conf as host:port strings. Loopback
// addresses are skipped: they are the host's own stub resolver and mean nothing to a guest, and
// forwarding to them from the bridge address would not reach them anyway; skip lists more
// addresses to leave out (the bridge's own).
func ParseResolvConf(data []byte, skip ...netip.Addr) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		a, err := netip.ParseAddr(strings.SplitN(f[1], "%", 2)[0])
		if err != nil || a.IsLoopback() || a.IsUnspecified() {
			continue
		}
		omit := false
		for _, s := range skip {
			omit = omit || a == s
		}
		if !omit {
			out = append(out, net.JoinHostPort(a.String(), "53"))
		}
	}
	return out
}
