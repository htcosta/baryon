package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// DefaultLeaseTime is how long clients are told they may keep an address. Addresses are
// reserved for the instance by the pool, so a long time only reduces renewal traffic.
const DefaultLeaseTime = 12 * time.Hour

// DHCP ports.
const (
	dhcpServerPort = 67
	dhcpClientPort = 68
)

// DHCP answers DHCPv4 requests for the instances of one network. It only serves MAC addresses
// that hold a lease in the pool: anything else on the bridge is ignored, so a stray or hostile
// client cannot take an address.
type DHCP struct {
	Pool      *Pool
	DNS       netip.Addr // handed to clients as their resolver; invalid to send none
	Domain    string     // search domain handed to clients
	LeaseTime time.Duration
	Logf      func(format string, args ...any)

	// clientAddr overrides where broadcast replies go (default 255.255.255.255:68); tests set it.
	clientAddr *net.UDPAddr

	limiter     *logLimiter
	limiterOnce sync.Once
}

// logf logs through a limiter: a guest sends as many messages as it likes, and each one used to be a line in the journal.
func (d *DHCP) logf(format string, args ...any) {
	d.limiterOnce.Do(func() { d.limiter = newLogLimiter(d.Logf) })
	d.limiter.printf(format, args...)
}

// reply works out the answer to a client message, or nil when none should be sent.
func (d *DHCP) reply(req *dhcpMsg) *dhcpReply {
	if req.Op != 1 {
		return nil
	}
	mac := net.HardwareAddr(req.CHAddr[:]).String()
	lease, ok := d.Pool.ByMAC(mac)
	if !ok {
		d.logf("dhcp: ignoring message type %d from unknown mac %s", req.Type(), mac)
		return nil
	}
	self := d.Pool.Gateway()

	switch req.Type() {
	case dhcpDiscover:
		return d.build(req, lease, dhcpOffer)
	case dhcpRequest:
		// A client that picked another server's offer names that server: stay out of it.
		if sid, ok := req.ip(optServerID); ok && sid != self {
			return nil
		}
		want, ok := req.ip(optRequestedIP)
		if !ok {
			want = req.CIAddr // renewing or rebinding
		}
		if want != lease.Addr {
			return d.build(req, lease, dhcpNak)
		}
		return d.build(req, lease, dhcpAck)
	}
	return nil // release, decline, inform: nothing to answer, the address belongs to the instance
}

func (d *DHCP) build(req *dhcpMsg, lease Lease, kind byte) *dhcpReply {
	self := d.Pool.Gateway()
	yi := lease.Addr
	if kind == dhcpNak {
		yi = netip.IPv4Unspecified()
	}
	r := newReply(req, kind, yi, self)
	if kind != dhcpNak {
		lt := d.LeaseTime
		if lt == 0 {
			lt = DefaultLeaseTime
		}
		r.add(optSubnetMask, net.CIDRMask(d.Pool.Prefix().Bits(), 32))
		r.add(optRouter, self.AsSlice())
		r.add(optHostName, []byte(lease.Name))
		r.addUint32(optLeaseTime, uint32(lt/time.Second))
		r.addUint32(optRenewTime, uint32(lt/2/time.Second))
		r.addUint32(optRebindTime, uint32(lt*7/8/time.Second))
		if d.DNS.IsValid() {
			r.add(optDNS, d.DNS.AsSlice())
		}
		if d.Domain != "" {
			r.add(optDomainName, []byte(d.Domain))
		}
	}
	d.logf("dhcp: %s %s (%s)", map[byte]string{dhcpOffer: "offer", dhcpAck: "ack", dhcpNak: "nak"}[kind], lease.Addr, lease.Name)
	return r
}

// destination says where a reply goes (RFC 2131 section 4.3.2): back to a client that already
// has an address, else broadcast, because a client without an address cannot be reached otherwise.
func (d *DHCP) destination(req *dhcpMsg, kind byte) *net.UDPAddr {
	switch {
	case req.CIAddr.IsValid() && !req.CIAddr.IsUnspecified() && kind != dhcpNak:
		return &net.UDPAddr{IP: req.CIAddr.AsSlice(), Port: dhcpClientPort}
	case d.clientAddr != nil:
		return d.clientAddr
	}
	return &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpClientPort}
}

// Serve answers requests on conn until it is closed, and returns why it stopped (nil when the
// conn was closed). The conn is normally made by ListenDHCP; tests pass a loopback socket.
func (d *DHCP) Serve(conn net.PacketConn) error {
	buf := make([]byte, dhcpMaxLen)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		req, err := parseDHCP(buf[:n])
		if err != nil {
			d.logf("dhcp: dropping malformed message: %v", err)
			continue
		}
		r := d.reply(req)
		if r == nil {
			continue
		}
		if _, err := conn.WriteTo(r.bytes(), d.destination(req, r.kind)); err != nil && !errors.Is(err, net.ErrClosed) {
			d.logf("dhcp: sending reply: %v", err)
		}
	}
}

// ListenDHCP opens the DHCP server socket (UDP port 67) bound to one interface, so requests
// and replies never cross to other networks the host is on.
func ListenDHCP(iface string) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
		}); err != nil {
			return err
		}
		return serr
	}}
	conn, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", dhcpServerPort))
	if err != nil {
		return nil, fmt.Errorf("listen for dhcp on %s: %w", iface, err)
	}
	return conn, nil
}
