package network

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"
)

const testMAC = "52:54:00:00:00:01"

// request encodes a client message the way a real client would.
func request(t *testing.T, mac string, kind byte, opts map[byte][]byte, ciaddr netip.Addr) []byte {
	t.Helper()
	hw, err := net.ParseMAC(mac)
	if err != nil {
		t.Fatal(err)
	}
	r := &dhcpReply{m: &dhcpMsg{Op: 1, HType: 1, XID: 0xdeadbeef, CIAddr: ciaddr}}
	copy(r.m.CHAddr[:], hw)
	r.add(optMessageType, []byte{kind})
	for code, v := range opts {
		r.add(code, v)
	}
	return r.bytes()
}

func testDHCP(t *testing.T) (*DHCP, Lease) {
	t.Helper()
	p := mustPool(t, "10.87.0.0/24", "")
	l, err := p.Allocate("web", testMAC)
	if err != nil {
		t.Fatal(err)
	}
	return &DHCP{Pool: p, DNS: p.Gateway(), Domain: "baryon.internal", LeaseTime: time.Hour}, l
}

func parse(t *testing.T, b []byte) *dhcpMsg {
	t.Helper()
	m, err := parseDHCP(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDiscoverGetsAnOfferWithTheNetworkSettings(t *testing.T) {
	d, lease := testDHCP(t)
	req := parse(t, request(t, testMAC, dhcpDiscover, nil, netip.Addr{}))
	r := d.reply(req)
	if r == nil {
		t.Fatal("no reply")
	}
	b := r.bytes()
	if len(b) < dhcpMinLen {
		t.Errorf("reply is %d bytes, BOOTP wants at least %d", len(b), dhcpMinLen)
	}
	m := parse(t, b)
	if m.Op != 2 || m.XID != 0xdeadbeef || m.Type() != dhcpOffer || m.YIAddr != lease.Addr {
		t.Fatalf("reply = %+v", m)
	}
	ip := func(code byte) string { a, _ := m.ip(code); return a.String() }
	if ip(optServerID) != "10.87.0.1" || ip(optRouter) != "10.87.0.1" || ip(optDNS) != "10.87.0.1" {
		t.Errorf("server/router/dns = %s/%s/%s", ip(optServerID), ip(optRouter), ip(optDNS))
	}
	if got := net.IP(m.Options[optSubnetMask]).String(); got != "255.255.255.0" {
		t.Errorf("mask = %s", got)
	}
	if got := binary.BigEndian.Uint32(m.Options[optLeaseTime]); got != 3600 {
		t.Errorf("lease time = %d", got)
	}
	if string(m.Options[optDomainName]) != "baryon.internal" || string(m.Options[optHostName]) != "web" {
		t.Errorf("domain/host = %q/%q", m.Options[optDomainName], m.Options[optHostName])
	}
}

func TestRequestForTheLeasedAddressIsAcked(t *testing.T) {
	d, lease := testDHCP(t)
	opts := map[byte][]byte{optRequestedIP: lease.Addr.AsSlice(), optServerID: d.Pool.Gateway().AsSlice()}
	r := d.reply(parse(t, request(t, testMAC, dhcpRequest, opts, netip.Addr{})))
	if r == nil || r.kind != dhcpAck {
		t.Fatalf("reply = %+v", r)
	}
}

func TestRenewalWithoutRequestedIPUsesTheClientAddress(t *testing.T) {
	d, lease := testDHCP(t)
	req := parse(t, request(t, testMAC, dhcpRequest, nil, lease.Addr))
	r := d.reply(req)
	if r == nil || r.kind != dhcpAck {
		t.Fatalf("reply = %+v", r)
	}
	if dst := d.destination(req, r.kind); !dst.IP.Equal(lease.Addr.AsSlice()) || dst.Port != 68 {
		t.Errorf("a renewal goes to the client, got %v", dst)
	}
}

func TestRequestForAnotherAddressIsNaked(t *testing.T) {
	d, _ := testDHCP(t)
	opts := map[byte][]byte{optRequestedIP: {10, 88, 0, 99}}
	req := parse(t, request(t, testMAC, dhcpRequest, opts, netip.Addr{}))
	r := d.reply(req)
	if r == nil || r.kind != dhcpNak || r.m.YIAddr != netip.IPv4Unspecified() {
		t.Fatalf("reply = %+v", r)
	}
	if _, ok := parse(t, r.bytes()).Options[optRouter]; ok {
		t.Error("a NAK carries network settings")
	}
	if dst := d.destination(req, dhcpNak); !dst.IP.Equal(net.IPv4bcast) {
		t.Errorf("a NAK is broadcast, got %v", dst)
	}
}

func TestOtherServersAndUnknownClientsAreIgnored(t *testing.T) {
	d, lease := testDHCP(t)
	other := map[byte][]byte{optRequestedIP: lease.Addr.AsSlice(), optServerID: {192, 168, 1, 1}}
	if r := d.reply(parse(t, request(t, testMAC, dhcpRequest, other, netip.Addr{}))); r != nil {
		t.Error("answered a request meant for another server")
	}
	if r := d.reply(parse(t, request(t, "52:54:00:aa:bb:cc", dhcpDiscover, nil, netip.Addr{}))); r != nil {
		t.Error("answered a client that has no lease")
	}
	for _, kind := range []byte{dhcpRelease, dhcpDecline, dhcpInform} {
		if r := d.reply(parse(t, request(t, testMAC, kind, nil, lease.Addr))); r != nil {
			t.Errorf("answered message type %d", kind)
		}
	}
}

func TestRepliesFromAServerAreNotAnswered(t *testing.T) {
	d, _ := testDHCP(t)
	m := parse(t, request(t, testMAC, dhcpDiscover, nil, netip.Addr{}))
	m.Op = 2
	if d.reply(m) != nil {
		t.Error("answered a BOOTREPLY")
	}
}

func TestParseRejectsMalformedMessages(t *testing.T) {
	good := request(t, testMAC, dhcpDiscover, nil, netip.Addr{})
	mut := func(f func(b []byte) []byte) []byte { return f(append([]byte(nil), good...)) }
	for name, b := range map[string][]byte{
		"empty":         nil,
		"short":         good[:100],
		"no cookie":     mut(func(b []byte) []byte { b[236] = 0; return b }),
		"not ethernet":  mut(func(b []byte) []byte { b[1] = 6; return b }),
		"wrong hlen":    mut(func(b []byte) []byte { b[2] = 8; return b }),
		"truncated opt": mut(func(b []byte) []byte { return append(b[:240], optHostName, 50, 'a') }),
		"opt no length": mut(func(b []byte) []byte { return append(b[:240], optHostName) }),
	} {
		if _, err := parseDHCP(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFirstDuplicateOptionWins(t *testing.T) {
	b := request(t, testMAC, dhcpDiscover, nil, netip.Addr{})
	b = append(b[:240], optHostName, 1, 'a', optHostName, 1, 'b', optEnd)
	if m := parse(t, b); string(m.Options[optHostName]) != "a" {
		t.Errorf("hostname = %q", m.Options[optHostName])
	}
}

func FuzzParseDHCP(f *testing.F) {
	d := &DHCP{Pool: mustPoolF(f)}
	d.Pool.Allocate("web", testMAC)
	f.Add(rawRequest(testMAC, dhcpDiscover))
	f.Add(rawRequest(testMAC, dhcpRequest))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := parseDHCP(b)
		if err != nil {
			return
		}
		if r := d.reply(m); r != nil {
			if _, err := parseDHCP(r.bytes()); err != nil {
				t.Fatalf("own reply does not parse: %v", err)
			}
		}
	})
}

func mustPoolF(f *testing.F) *Pool {
	p, err := OpenPool(netip.MustParsePrefix("10.87.0.0/24"), "")
	if err != nil {
		f.Fatal(err)
	}
	return p
}

func rawRequest(mac string, kind byte) []byte {
	hw, _ := net.ParseMAC(mac)
	r := &dhcpReply{m: &dhcpMsg{Op: 1, HType: 1, XID: 1}}
	copy(r.m.CHAddr[:], hw)
	r.add(optMessageType, []byte{kind})
	return r.bytes()
}

// A real exchange over UDP sockets: the server and a client talk through the kernel.
func TestServeOverUDP(t *testing.T) {
	d, lease := testDHCP(t)
	srv, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	d.clientAddr = client.LocalAddr().(*net.UDPAddr)
	done := make(chan error, 1)
	go func() { done <- d.Serve(srv) }()

	exchange := func(b []byte) *dhcpMsg {
		t.Helper()
		if _, err := client.WriteTo(b, srv.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		client.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 1500)
		n, _, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatal(err)
		}
		return parse(t, buf[:n])
	}
	if m := exchange(request(t, testMAC, dhcpDiscover, nil, netip.Addr{})); m.Type() != dhcpOffer || m.YIAddr != lease.Addr {
		t.Fatalf("offer = %+v", m)
	}
	opts := map[byte][]byte{optRequestedIP: lease.Addr.AsSlice()}
	if m := exchange(request(t, testMAC, dhcpRequest, opts, netip.Addr{})); m.Type() != dhcpAck {
		t.Fatalf("ack = %+v", m)
	}

	// Garbage and unknown clients get no answer and do not stop the server.
	client.WriteTo([]byte("not dhcp"), srv.LocalAddr())
	client.WriteTo(request(t, "52:54:00:aa:bb:cc", dhcpDiscover, nil, netip.Addr{}), srv.LocalAddr())
	if m := exchange(request(t, testMAC, dhcpDiscover, nil, netip.Addr{})); m.Type() != dhcpOffer {
		t.Fatalf("server stopped answering after bad input: %+v", m)
	}

	srv.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v after a normal close", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after the socket was closed")
	}
}
