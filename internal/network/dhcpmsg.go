package network

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
)

// This file is the part of RFC 2131 (message layout) and RFC 2132 (options) that a server
// needs. It replaces github.com/insomniacslk/dhcp, which pulls in unmaintained modules and
// so fails the dependency gate.

// DHCP message types (option 53).
const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpDecline  = 4
	dhcpAck      = 5
	dhcpNak      = 6
	dhcpRelease  = 7
	dhcpInform   = 8
)

// DHCP option codes used here.
const (
	optPad         = 0
	optSubnetMask  = 1
	optRouter      = 3
	optDNS         = 6
	optHostName    = 12
	optDomainName  = 15
	optRequestedIP = 50
	optLeaseTime   = 51
	optMessageType = 53
	optServerID    = 54
	optMessage     = 56
	optRenewTime   = 58
	optRebindTime  = 59
	optEnd         = 255
)

const (
	dhcpHeaderLen = 236
	dhcpMinLen    = 300 // BOOTP: some old clients drop shorter replies
	dhcpMaxLen    = 1500
)

var dhcpCookie = [4]byte{99, 130, 83, 99}

// dhcpMsg is a decoded DHCP message.
type dhcpMsg struct {
	Op      byte // 1 request, 2 reply
	HType   byte
	XID     uint32
	Flags   uint16
	CIAddr  netip.Addr
	YIAddr  netip.Addr
	SIAddr  netip.Addr
	GIAddr  netip.Addr
	CHAddr  [6]byte // only Ethernet clients (htype 1, hlen 6) are served
	Options map[byte][]byte
}

var errNotEthernet = errors.New("only ethernet clients are supported")

// parseDHCP decodes a datagram. It never reads outside b and rejects what it does not serve.
func parseDHCP(b []byte) (*dhcpMsg, error) {
	if len(b) < dhcpHeaderLen+len(dhcpCookie) {
		return nil, fmt.Errorf("message of %d bytes is too short", len(b))
	}
	if [4]byte(b[dhcpHeaderLen:dhcpHeaderLen+4]) != dhcpCookie {
		return nil, errors.New("bad magic cookie")
	}
	if b[1] != 1 || b[2] != 6 {
		return nil, errNotEthernet
	}
	addr := func(off int) netip.Addr { return netip.AddrFrom4([4]byte(b[off : off+4])) }
	m := &dhcpMsg{
		Op: b[0], HType: b[1],
		XID:    binary.BigEndian.Uint32(b[4:8]),
		Flags:  binary.BigEndian.Uint16(b[10:12]),
		CIAddr: addr(12), YIAddr: addr(16), SIAddr: addr(20), GIAddr: addr(24),
		Options: map[byte][]byte{},
	}
	copy(m.CHAddr[:], b[28:34])

	opts := b[dhcpHeaderLen+len(dhcpCookie):]
	for i := 0; i < len(opts); {
		code := opts[i]
		i++
		if code == optPad {
			continue
		}
		if code == optEnd {
			break
		}
		if i >= len(opts) || i+1+int(opts[i]) > len(opts) {
			return nil, fmt.Errorf("option %d is truncated", code)
		}
		n := int(opts[i])
		if _, dup := m.Options[code]; !dup {
			m.Options[code] = opts[i+1 : i+1+n]
		}
		i += 1 + n
	}
	return m, nil
}

// Type returns the message type option, or 0.
func (m *dhcpMsg) Type() byte {
	if v := m.Options[optMessageType]; len(v) == 1 {
		return v[0]
	}
	return 0
}

// ip returns an option that holds one IPv4 address.
func (m *dhcpMsg) ip(code byte) (netip.Addr, bool) {
	if v := m.Options[code]; len(v) == 4 {
		return netip.AddrFrom4([4]byte(v)), true
	}
	return netip.Addr{}, false
}

// reply is a message under construction.
type dhcpReply struct {
	m    *dhcpMsg
	kind byte
	opts []byte
}

// newReply starts a reply to req: same transaction, client hardware address and flags.
func newReply(req *dhcpMsg, kind byte, yiaddr, server netip.Addr) *dhcpReply {
	r := &dhcpReply{kind: kind, m: &dhcpMsg{Op: 2, HType: 1, XID: req.XID, Flags: req.Flags, GIAddr: req.GIAddr,
		CHAddr: req.CHAddr, YIAddr: yiaddr, SIAddr: server}}
	r.add(optMessageType, []byte{kind})
	r.add(optServerID, server.AsSlice())
	return r
}

func (r *dhcpReply) add(code byte, v []byte) {
	if len(v) > 255 {
		v = v[:255]
	}
	r.opts = append(r.opts, code, byte(len(v)))
	r.opts = append(r.opts, v...)
}

func (r *dhcpReply) addUint32(code byte, v uint32) {
	r.add(code, binary.BigEndian.AppendUint32(nil, v))
}

// bytes encodes the reply.
func (r *dhcpReply) bytes() []byte {
	b := make([]byte, dhcpHeaderLen, dhcpMinLen)
	b[0], b[1], b[2] = r.m.Op, r.m.HType, 6
	binary.BigEndian.PutUint32(b[4:8], r.m.XID)
	binary.BigEndian.PutUint16(b[10:12], r.m.Flags)
	for off, a := range map[int]netip.Addr{12: r.m.CIAddr, 16: r.m.YIAddr, 20: r.m.SIAddr, 24: r.m.GIAddr} {
		if a.Is4() {
			a4 := a.As4()
			copy(b[off:], a4[:])
		}
	}
	copy(b[28:], r.m.CHAddr[:])
	b = append(b, dhcpCookie[:]...)
	b = append(b, r.opts...)
	b = append(b, optEnd)
	for len(b) < dhcpMinLen {
		b = append(b, optPad)
	}
	return b
}
