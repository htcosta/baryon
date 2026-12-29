package network

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// listenBoth opens a UDP socket and a TCP listener on the same loopback port.
func listenBoth(t *testing.T) (net.PacketConn, net.Listener, string) {
	t.Helper()
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenPacket("udp4", tcp.Addr().String())
	if err != nil {
		tcp.Close()
		t.Fatal(err)
	}
	return udp, tcp, tcp.Addr().String()
}

// startDNS runs handler h on loopback and returns its address.
func startDNS(t *testing.T, h dns.Handler, serve func(udp net.PacketConn, tcp net.Listener) (*DNSServer, error)) string {
	t.Helper()
	udp, tcp, addr := listenBoth(t)
	s, err := serve(udp, tcp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return addr
}

func query(t *testing.T, addr, network, name string, qtype uint16) *dns.Msg {
	t.Helper()
	m := new(dns.Msg).SetQuestion(name, qtype)
	c := &dns.Client{Net: network, Timeout: 3 * time.Second}
	r, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// upstream is a resolver that knows example.com. Over UDP it answers truncated for "big.example.com.",
// so the forwarder has to retry over TCP.
func startUpstream(t *testing.T) string {
	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg).SetReply(r)
		q := r.Question[0]
		switch {
		case q.Name == "big.example.com." && w.RemoteAddr().Network() == "udp":
			m.Truncated = true
		case q.Name == "9.9.9.9.in-addr.arpa.":
			m.Answer = append(m.Answer, &dns.PTR{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 60}, Ptr: "dns9.example.com."})
		case q.Name == "example.com." || q.Name == "big.example.com.":
			m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 7)})
		default:
			m.Rcode = dns.RcodeNameError
		}
		w.WriteMsg(m)
	})
	udp, tcp, addr := listenBoth(t)
	var servers []*dns.Server
	for _, s := range []*dns.Server{{PacketConn: udp, Handler: h}, {Listener: tcp, Handler: h}} {
		ready := make(chan struct{})
		s.NotifyStartedFunc = func() { close(ready) }
		go s.ActivateAndServe()
		<-ready
		servers = append(servers, s)
	}
	t.Cleanup(func() {
		for _, s := range servers {
			s.Shutdown()
		}
	})
	return addr
}

func testDNS(t *testing.T, upstream ...string) (*DNS, string) {
	t.Helper()
	p := mustPool(t, "10.87.0.0/24", "")
	p.Allocate("web", "52:54:00:00:00:01")
	// the tests ask from the loopback, which is no address of the network: they are let in
	d := &DNS{Pool: p, Domain: "baryon.internal", Upstream: upstream, Allow: func(netip.Addr) bool { return true }}
	return d, startDNS(t, d, d.Serve)
}

func aRecords(r *dns.Msg) []string {
	var out []string
	for _, rr := range r.Answer {
		if a, ok := rr.(*dns.A); ok {
			out = append(out, a.A.String())
		}
	}
	return out
}

func TestInstanceNamesResolveOverUDPAndTCP(t *testing.T) {
	_, addr := testDNS(t)
	for _, network := range []string{"udp", "tcp"} {
		r := query(t, addr, network, "web.baryon.internal.", dns.TypeA)
		if r.Rcode != dns.RcodeSuccess || !r.Authoritative || len(aRecords(r)) != 1 || aRecords(r)[0] != "10.87.0.2" {
			t.Errorf("%s: %v", network, r)
		}
	}
	if got := aRecords(query(t, addr, "udp", "WEB.Baryon.Internal.", dns.TypeA)); len(got) != 1 {
		t.Errorf("names are case-insensitive, got %v", got)
	}
	if got := aRecords(query(t, addr, "udp", "gateway.baryon.internal.", dns.TypeA)); len(got) != 1 || got[0] != "10.87.0.1" {
		t.Errorf("gateway = %v", got)
	}
}

func TestUnknownNamesInTheZoneAreNXDOMAINWithASOA(t *testing.T) {
	_, addr := testDNS(t)
	for _, name := range []string{"nope.baryon.internal.", "a.b.baryon.internal."} {
		r := query(t, addr, "udp", name, dns.TypeA)
		if r.Rcode != dns.RcodeNameError || len(r.Ns) != 1 || r.Ns[0].Header().Rrtype != dns.TypeSOA {
			t.Errorf("%s: %v", name, r)
		}
	}
}

func TestKnownNameWithoutThatRecordTypeIsNODATA(t *testing.T) {
	_, addr := testDNS(t)
	r := query(t, addr, "udp", "web.baryon.internal.", dns.TypeAAAA)
	if r.Rcode != dns.RcodeSuccess || len(r.Answer) != 0 || len(r.Ns) != 1 {
		t.Errorf("AAAA = %v", r)
	}
}

func TestReverseLookupOfInstanceAddresses(t *testing.T) {
	_, addr := testDNS(t)
	r := query(t, addr, "udp", "2.0.87.10.in-addr.arpa.", dns.TypePTR)
	if len(r.Answer) != 1 || r.Answer[0].(*dns.PTR).Ptr != "web.baryon.internal." {
		t.Errorf("PTR = %v", r)
	}
	if r := query(t, addr, "udp", "9.0.87.10.in-addr.arpa.", dns.TypePTR); r.Rcode != dns.RcodeNameError {
		t.Errorf("unleased address: rcode %d", r.Rcode)
	}
	if r := query(t, addr, "udp", "1.0.87.10.in-addr.arpa.", dns.TypePTR); len(r.Answer) != 1 || r.Answer[0].(*dns.PTR).Ptr != "gateway.baryon.internal." {
		t.Errorf("gateway PTR = %v", r)
	}
}

func TestOtherNamesAreForwarded(t *testing.T) {
	up := startUpstream(t)
	_, addr := testDNS(t, up)
	if got := aRecords(query(t, addr, "udp", "example.com.", dns.TypeA)); len(got) != 1 || got[0] != "192.0.2.7" {
		t.Errorf("forwarded answer = %v", got)
	}
	if r := query(t, addr, "udp", "missing.example.org.", dns.TypeA); r.Rcode != dns.RcodeNameError {
		t.Errorf("upstream NXDOMAIN not passed on: rcode %d", r.Rcode)
	}
	// A truncated UDP answer from the upstream is retried over TCP.
	if got := aRecords(query(t, addr, "udp", "big.example.com.", dns.TypeA)); len(got) != 1 {
		t.Errorf("truncated answer was not retried over tcp: %v", got)
	}
	// A reverse name of another network is not ours either.
	if r := query(t, addr, "udp", "9.9.9.9.in-addr.arpa.", dns.TypePTR); len(r.Answer) != 1 || r.Answer[0].(*dns.PTR).Ptr != "dns9.example.com." {
		t.Errorf("foreign PTR was not forwarded: %v", r)
	}
}

func TestForwardingSkipsADeadResolver(t *testing.T) {
	dead, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	deadAddr := dead.LocalAddr().String()
	dead.Close()
	up := startUpstream(t)
	_, addr := testDNS(t, deadAddr, up)
	if got := aRecords(query(t, addr, "udp", "example.com.", dns.TypeA)); len(got) != 1 {
		t.Errorf("answer = %v", got)
	}
}

func TestNoUpstreamRefusesAndDeadUpstreamsFail(t *testing.T) {
	_, addr := testDNS(t)
	if r := query(t, addr, "udp", "example.com.", dns.TypeA); r.Rcode != dns.RcodeRefused {
		t.Errorf("no upstream: rcode %d", r.Rcode)
	}
	dead, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	deadAddr := dead.LocalAddr().String()
	dead.Close()
	_, addr = testDNS(t, deadAddr)
	if r := query(t, addr, "udp", "example.com.", dns.TypeA); r.Rcode != dns.RcodeServerFailure {
		t.Errorf("dead upstream: rcode %d", r.Rcode)
	}
}

func TestMalformedQueries(t *testing.T) {
	_, addr := testDNS(t)
	two := new(dns.Msg).SetQuestion("a.baryon.internal.", dns.TypeA)
	two.Question = append(two.Question, dns.Question{Name: "b.baryon.internal.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
	c := &dns.Client{Timeout: 3 * time.Second}
	if r, _, err := c.Exchange(two, addr); err != nil || r.Rcode != dns.RcodeFormatError {
		t.Errorf("two questions: %v, %v", r, err)
	}
	notify := new(dns.Msg).SetNotify("baryon.internal.")
	if r, _, err := c.Exchange(notify, addr); err != nil || r.Rcode != dns.RcodeNotImplemented {
		t.Errorf("notify: %v, %v", r, err)
	}
}

func TestParseResolvConf(t *testing.T) {
	conf := []byte(`# generated
search lan
nameserver 127.0.0.53
nameserver 10.0.0.2
nameserver fe80::1%eth0
nameserver 10.87.0.1
nameserver 0.0.0.0
nameserver
options edns0
`)
	got := ParseResolvConf(conf, netip.MustParseAddr("10.87.0.1"))
	want := []string{"10.0.0.2:53", "[fe80::1]:53"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %v, want %v", got, want)
	}
}
