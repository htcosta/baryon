package network

import (
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// The server listens on the bridge address, which a routed packet from anywhere can reach: only the network's own addresses
// are answered.
func TestAQueryFromOutsideTheNetworkIsRefused(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	p.Allocate("web", "52:54:00:00:00:01")
	up := startUpstream(t)
	d := &DNS{Pool: p, Domain: "baryon.internal", Upstream: []string{up}} // no Allow: the default rule
	addr := startDNS(t, d, d.Serve)                                       // the test queries from 127.0.0.1
	for _, name := range []string{"web.baryon.internal.", "example.com."} {
		if r := query(t, addr, "udp", name, dns.TypeA); r.Rcode != dns.RcodeRefused || len(r.Answer) != 0 {
			t.Errorf("%s from outside the network: rcode %d with %d answers, want REFUSED and none", name, r.Rcode, len(r.Answer))
		}
	}
	if r := query(t, addr, "tcp", "web.baryon.internal.", dns.TypeA); r.Rcode != dns.RcodeRefused {
		t.Errorf("over tcp: rcode %d, want REFUSED", r.Rcode)
	}
}

func TestAddressesOfTheNetworkAreAnswered(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	d := &DNS{Pool: p}
	for a, want := range map[string]bool{"10.87.0.2": true, "10.87.0.1": true, "10.87.1.2": false, "127.0.0.1": false, "192.168.1.5": false, "::ffff:10.87.0.9": true} {
		if got := d.allowed(netip.MustParseAddr(a)); got != want {
			t.Errorf("allowed(%s) = %v, want %v", a, got, want)
		}
	}
}

// silentUpstream accepts queries and never answers: every forwarded lookup then takes the whole upstream timeout.
func silentUpstream(t *testing.T) string {
	udp, tcp, addr := listenBoth(t)
	t.Cleanup(func() { udp.Close(); tcp.Close() })
	return addr
}

func TestLookupsInFlightAreBoundedPerSourceAndInAll(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	d := &DNS{Pool: p, Upstream: []string{"192.0.2.1:53"}}
	taken := 0
	for i := 0; i < maxForwardsPerSource+5; i++ {
		if d.enter("10.87.0.2") {
			taken++
		}
	}
	if taken != maxForwardsPerSource {
		t.Errorf("one source got %d lookups in flight, want %d", taken, maxForwardsPerSource)
	}
	if !d.enter("10.87.0.3") {
		t.Error("another guest was shut out by the first one")
	}
	for i := 0; ; i++ { // many sources: the total is bounded as well
		if !d.enter(fmt.Sprintf("10.87.1.%d", i)) {
			break
		}
		if i > 2*maxForwards {
			t.Fatal("no overall limit")
		}
	}
	if d.forwards > maxForwards {
		t.Errorf("%d lookups in flight, over the limit of %d", d.forwards, maxForwards)
	}
	for src := range d.perSource {
		for d.perSource[src] > 0 {
			d.leave(src)
		}
	}
	if d.forwards != 0 || len(d.perSource) != 0 {
		t.Errorf("after all lookups ended: %d in flight, %d sources counted", d.forwards, len(d.perSource))
	}
}

func TestAGuestThatFloodsASlowUpstreamIsAnsweredServfailInsteadOfPilingUp(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	d := &DNS{Pool: p, Domain: "baryon.internal", Upstream: []string{silentUpstream(t)}, Allow: func(netip.Addr) bool { return true }}
	addr := startDNS(t, d, d.Serve)
	var wg sync.WaitGroup
	rcodes := make(chan int, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m := new(dns.Msg).SetQuestion(fmt.Sprintf("n%d.example.com.", i), dns.TypeA)
			c := &dns.Client{Timeout: 10 * time.Second}
			r, _, err := c.Exchange(m, addr)
			if err != nil {
				rcodes <- -1
				return
			}
			rcodes <- r.Rcode
		}(i)
	}
	wg.Wait()
	close(rcodes)
	servfail := 0
	for rc := range rcodes {
		if rc == dns.RcodeServerFailure {
			servfail++
		}
	}
	if servfail != 40 { // the first 16 time out upstream and answer SERVFAIL, the other 24 at once: all SERVFAIL
		t.Errorf("%d of 40 answers were SERVFAIL", servfail)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.forwards != 0 {
		t.Errorf("%d lookups still counted in flight after all were answered", d.forwards)
	}
}

func TestTheLogLetsABurstThroughAndSaysWhatItHeldBack(t *testing.T) {
	var lines []string
	l := newLogLimiter(func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) })
	clk := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return clk }
	for i := 0; i < 100; i++ {
		l.printf("dhcp: ignoring message %d", i)
	}
	if len(lines) != logBurst {
		t.Fatalf("%d lines logged for 100 messages, want the burst of %d", len(lines), logBurst)
	}
	clk = clk.Add(logWindow + time.Second)
	l.printf("later")
	if len(lines) != logBurst+2 || !strings.Contains(lines[logBurst], "80 similar messages") || lines[logBurst+1] != "later" {
		t.Errorf("after the window: %q", lines[logBurst:])
	}
	var nilLimiter *logLimiter
	nilLimiter.printf("a limiter that is not there must not crash")
}

func TestAGuestSendingEndlessDHCPMessagesDoesNotFloodTheLog(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	var mu sync.Mutex
	n := 0
	d := &DHCP{Pool: p, Logf: func(string, ...any) { mu.Lock(); n++; mu.Unlock() }}
	for i := 0; i < 500; i++ {
		req := &dhcpMsg{Op: 1}
		req.CHAddr[0], req.CHAddr[1] = 0x52, byte(i) // a MAC that holds no lease
		d.reply(req)
	}
	mu.Lock()
	defer mu.Unlock()
	if n > logBurst+1 {
		t.Errorf("500 messages from unknown clients made %d log lines", n)
	}
}
