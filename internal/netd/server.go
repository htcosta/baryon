package netd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
	"sort"
	"sync"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/network"
)

// Cred is who is at the other end of a connection, as the kernel says (SO_PEERCRED).
type Cred struct {
	UID, GID uint32
	PID      int32
}

// Netns is a network namespace held open, and whose it is.
type Netns struct {
	File *os.File
	// OwnerUID is the user that made the user namespace the network namespace belongs to; 0 when that is the initial one, which is root's.
	OwnerUID uint32
}

// Close lets go of the namespace.
func (n *Netns) Close() error { return n.File.Close() }

// System is what the helper does to the host; the real one is SysSystem (sys_linux.go), the tests use a fake.
type System interface {
	network.Host
	ListenDHCP(iface string) (net.PacketConn, error)
	ListenDNS(addr netip.Addr) (net.PacketConn, net.Listener, error)
	SetTapOwner(name string, uid, gid uint32) error
	// TapInfo says whether a device of that name exists, whether it is a tap, and whose.
	TapInfo(name string) (exists, isTap bool, uid uint32)
	CountTaps(uid uint32) (int, error)
	// CountLinks counts the host ends of container links on these bridges.
	CountLinks(bridges []string) (int, error)
	LinkExists(name string) bool
	// OpenNetns pins the network namespace of a process, so that what is checked about it is what is used. A process that is
	// gone, or that a descriptor cannot be made for, is an error.
	OpenNetns(pid int) (*Netns, error)
	// OwnsDHCP says whether f is a socket such as ListenDHCP(iface) makes: one that only the helper can have made.
	OwnsDHCP(f *os.File, iface string) bool
}

// ActualTap is the name of the tap device of a user for a logical name (network.TapName): the helper's, not the user's, so that one
// user cannot take the name another's guest is to use. The daemon computes the same, for the name QEMU opens.
func ActualTap(uid uint32, logical string) string { return "bn" + nameHash(uid, logical) }

// ActualLink is the name of the host end of a container's link.
func ActualLink(uid uint32, logical string) string { return "bv" + nameHash(uid, logical) }

func nameHash(uid uint32, logical string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d/%s", uid, logical)))
	return hex.EncodeToString(sum[:])[:10]
}

var (
	logicalRe = regexp.MustCompile(`^bn[0-9a-f]{10}$`)      // what network.TapName makes
	ifNameRe  = regexp.MustCompile(`^[a-z][a-z0-9]{0,14}$`) // the name inside the container
)

// Server is the helper.
type Server struct {
	Policy   *Policy
	Sys      System
	Accounts Accounts
	Logf     func(format string, args ...any)

	mu      sync.Mutex
	holders map[string]*session // the user of each nat network
	down    map[string]string   // why a network could not be made
	opMu    sync.Mutex          // one change to the host at a time
}

type session struct{ cred Cred }

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) accounts() Accounts {
	if s.Accounts == nil {
		return SysAccounts{}
	}
	return s.Accounts
}

// Setup makes the bridges and the NAT of the policy, and records the networks that could not be made. It is what the helper does at
// start: a user's request only takes what is there.
func (s *Server) Setup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = map[string]string{}
	s.holders = map[string]*session{}
	var rules []network.NATRule
	var nat []string
	for _, name := range s.names() {
		n := s.Policy.Networks[name]
		if n.Mode == config.ModeBridged {
			if err := s.Sys.CheckBridge(n.Bridge); err != nil {
				s.down[name] = err.Error()
				s.logf("network %s: unavailable: %v", name, err)
			}
			continue
		}
		pre := netip.MustParsePrefix(n.Subnet)
		if _, err := s.Sys.EnsureBridge(n.Bridge, netip.PrefixFrom(n.Gateway(), pre.Bits())); err != nil {
			s.down[name] = err.Error()
			s.logf("network %s: unavailable: %v", name, err)
			continue
		}
		nat = append(nat, name)
		rules = append(rules, network.NATRule{Subnet: pre, Bridge: n.Bridge, Isolated: n.Isolated})
		s.logf("network %s: up (%s on %s)", name, n.Mode, n.Bridge)
	}
	if err := s.Sys.SetNAT(rules); err != nil {
		for _, name := range nat {
			s.down[name] = "nat: " + err.Error()
		}
		s.logf("nat: %v", err)
	}
}

// Bridges are the bridges of the nat networks that are up, for the firewall keeper.
func (s *Server) Bridges() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, name := range s.names() {
		if n := s.Policy.Networks[name]; n.Mode == config.ModeNAT && s.down[name] == "" {
			out = append(out, n.Bridge)
		}
	}
	return out
}

func (s *Server) names() []string {
	out := make([]string, 0, len(s.Policy.Networks))
	for name := range s.Policy.Networks {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Serve accepts connections on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l *net.UnixListener) error {
	go func() { <-ctx.Done(); l.Close() }()
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		cred, err := peerCred(c)
		if err != nil {
			s.logf("a connection without credentials: %v", err)
			c.Close()
			continue
		}
		go s.ServeConn(c, cred)
	}
}

// ServeConn answers the requests of one connection until it closes; what the connection holds is let go then.
func (s *Server) ServeConn(c *net.UnixConn, cred Cred) {
	defer c.Close()
	sess := &session{cred: cred}
	defer s.release(sess)
	for {
		var req Request
		proof, err := readMsg(c, &req, 1)
		if err == nil && len(proof) > 0 && !(req.Op == OpOpen && req.Lease) {
			err = fmt.Errorf("a descriptor with %q, which takes none", req.Op)
		}
		if err != nil {
			closeAll(proof)
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.logf("uid %d pid %d: %v", cred.UID, cred.PID, err)
			}
			return
		}
		resp, files := s.handle(sess, req, proof)
		closeAll(proof)
		err = writeMsg(c, resp, files)
		for _, f := range files {
			f.Close()
		}
		if err != nil {
			s.logf("uid %d pid %d: %v", cred.UID, cred.PID, err)
			return
		}
	}
}

func closeAll(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

func (s *Server) release(sess *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, h := range s.holders {
		if h == sess {
			delete(s.holders, name)
		}
	}
}

func fail(code, format string, a ...any) (Response, []*os.File) {
	return Response{Code: code, Error: fmt.Sprintf(format, a...)}, nil
}

// handle does one request. Nothing the request names is used before it has been checked against the policy and the caller.
func (s *Server) handle(sess *session, r Request, proof []*os.File) (Response, []*os.File) {
	switch r.Op {
	case OpNetworks:
		return s.networks(sess), nil
	case OpOpen:
		return s.open(sess, r, proof)
	case OpTap:
		return s.tap(sess, r)
	case OpUntap:
		return s.untap(sess, r)
	case OpLink:
		return s.link(sess, r)
	}
	return fail(CodeInvalid, "unknown request %q", r.Op)
}

// deny is the answer to a network the caller may not use. A network that is not there says the same, so that the list of networks
// cannot be probed by name.
func (s *Server) deny(sess *session, op, network string) (Response, []*os.File) {
	s.logf("uid %d pid %d: %s %q refused: not allowed", sess.cred.UID, sess.cred.PID, op, network)
	return fail(CodeDenied, "network %q does not exist, or is not for you", network)
}

func (s *Server) networks(sess *session) Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []NetworkInfo
	for _, name := range s.names() {
		if !s.Policy.Allowed(name, sess.cred, s.accounts()) {
			continue
		}
		n := s.Policy.Networks[name]
		info := NetworkInfo{Name: name, Mode: n.Mode, Bridge: n.Bridge, Subnet: n.Subnet, Isolated: n.Isolated, Up: s.down[name] == "", Error: s.down[name]}
		if n.Mode == config.ModeNAT {
			info.Gateway = n.Gateway().String()
		}
		switch h := s.holders[name]; {
		case h == sess:
			info.HeldBy = "you"
		case h != nil:
			info.HeldBy = "another user"
		}
		out = append(out, info)
	}
	return Response{OK: true, Networks: out}
}

// usable finds a network the caller may use that is up, and answers the refusal when there is none.
func (s *Server) usable(sess *session, op, name string) (PolicyNetwork, *Response) {
	if !s.Policy.Allowed(name, sess.cred, s.accounts()) {
		r, _ := s.deny(sess, op, name)
		return PolicyNetwork{}, &r
	}
	s.mu.Lock()
	why := s.down[name]
	s.mu.Unlock()
	if why != "" {
		r, _ := fail(CodeUnavailable, "network %q is not up: %s", name, why)
		return PolicyNetwork{}, &r
	}
	return s.Policy.Networks[name], nil
}

func (s *Server) open(sess *session, r Request, proof []*os.File) (Response, []*os.File) {
	n, refused := s.usable(sess, OpOpen, r.Network)
	if refused != nil {
		return *refused, nil
	}
	if n.Mode == config.ModeBridged {
		return Response{OK: true}, nil // a bridge of the administrator's has nothing of ours to serve
	}
	// A lease without the proof would let a second user of the policy onto a segment somebody else is serving.
	if r.Lease && (len(proof) != 1 || !s.Sys.OwnsDHCP(proof[0], n.Bridge)) {
		s.logf("uid %d pid %d: taking %q again refused: not its DHCP socket", sess.cred.UID, sess.cred.PID, r.Network)
		return fail(CodeDenied, "to take network %q again, send the DHCP socket it was opened with", r.Network)
	}
	s.mu.Lock()
	if h := s.holders[r.Network]; h != nil && h != sess {
		s.mu.Unlock()
		s.logf("uid %d pid %d: open %q refused: held by uid %d", sess.cred.UID, sess.cred.PID, r.Network, h.cred.UID)
		return fail(CodeBusy, "network %q is in use by another user", r.Network)
	}
	s.holders[r.Network] = sess
	s.mu.Unlock()
	if r.Lease {
		s.logf("uid %d pid %d: holds %q again", sess.cred.UID, sess.cred.PID, r.Network)
		return Response{OK: true}, nil
	}

	var files []*os.File
	undo := func() {
		for _, f := range files {
			f.Close()
		}
		s.mu.Lock()
		if s.holders[r.Network] == sess {
			delete(s.holders, r.Network)
		}
		s.mu.Unlock()
	}
	gw := n.Gateway()
	dhcp, err := s.Sys.ListenDHCP(n.Bridge)
	if err != nil {
		undo()
		return fail(CodeUnavailable, "%v", err)
	}
	defer dhcp.Close() // the descriptors sent are copies
	dnsUDP, dnsTCP, err := s.Sys.ListenDNS(gw)
	if err != nil {
		undo()
		return fail(CodeUnavailable, "%v", err)
	}
	defer dnsUDP.Close()
	defer dnsTCP.Close()
	for _, c := range []any{dhcp, dnsUDP, dnsTCP} {
		f, err := fileOf(c)
		if err != nil {
			undo()
			return fail(CodeUnavailable, "%v", err)
		}
		files = append(files, f)
	}
	s.logf("uid %d pid %d: opened %q", sess.cred.UID, sess.cred.PID, r.Network)
	return Response{OK: true, FDs: []string{"dhcp", "dns-udp", "dns-tcp"}}, files
}

func fileOf(c any) (*os.File, error) {
	switch v := c.(type) {
	case interface{ File() (*os.File, error) }:
		return v.File()
	}
	return nil, fmt.Errorf("a socket of type %T has no descriptor", c)
}

// holds says whether the caller has taken a nat network; a bridged one needs no taking.
func (s *Server) holds(sess *session, name string, n PolicyNetwork) bool {
	if n.Mode == config.ModeBridged {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holders[name] == sess
}

func (s *Server) tap(sess *session, r Request) (Response, []*os.File) {
	if !logicalRe.MatchString(r.Name) {
		return fail(CodeInvalid, "%q is not a tap name", r.Name)
	}
	n, refused := s.usable(sess, OpTap, r.Network)
	if refused != nil {
		return *refused, nil
	}
	if !s.holds(sess, r.Network, n) {
		return fail(CodeDenied, "open network %q before making taps on it", r.Network)
	}
	uid, actual := sess.cred.UID, ActualTap(sess.cred.UID, r.Name)

	s.opMu.Lock()
	defer s.opMu.Unlock()
	exists, isTap, owner := s.Sys.TapInfo(actual)
	switch {
	case exists && (!isTap || owner != uid):
		s.logf("uid %d pid %d: tap %s refused: it exists and is not theirs", uid, sess.cred.PID, actual)
		return fail(CodeDenied, "%s exists and is not yours", actual)
	case !exists:
		have, err := s.Sys.CountTaps(uid)
		if err != nil {
			return fail(CodeUnavailable, "%v", err)
		}
		if have >= s.Policy.Limits.TapsPerUser {
			return fail(CodeLimit, "you have %d taps, the most there may be", have)
		}
	}
	if err := s.Sys.EnsureTap(actual, n.Bridge); err != nil {
		return fail(CodeUnavailable, "%v", err)
	}
	if err := s.Sys.SetTapOwner(actual, uid, sess.cred.GID); err != nil {
		_ = s.Sys.DeleteTap(actual)
		return fail(CodeUnavailable, "%v", err)
	}
	return Response{OK: true, Name: actual}, nil
}

func (s *Server) untap(sess *session, r Request) (Response, []*os.File) {
	if !logicalRe.MatchString(r.Name) {
		return fail(CodeInvalid, "%q is not a tap name", r.Name)
	}
	uid, actual := sess.cred.UID, ActualTap(sess.cred.UID, r.Name)
	s.opMu.Lock()
	defer s.opMu.Unlock()
	exists, isTap, owner := s.Sys.TapInfo(actual)
	if !exists {
		return Response{OK: true, Name: actual}, nil
	}
	if !isTap || (owner != uid && uid != 0) {
		return fail(CodeDenied, "%s is not yours", actual)
	}
	if err := s.Sys.DeleteTap(actual); err != nil {
		return fail(CodeUnavailable, "%v", err)
	}
	return Response{OK: true, Name: actual}, nil
}

func (s *Server) link(sess *session, r Request) (Response, []*os.File) {
	if !logicalRe.MatchString(r.Name) {
		return fail(CodeInvalid, "%q is not a name for a link", r.Name)
	}
	if !ifNameRe.MatchString(r.IfName) {
		return fail(CodeInvalid, "%q is not an interface name", r.IfName)
	}
	if r.PID <= 0 {
		return fail(CodeInvalid, "pid %d", r.PID)
	}
	n, refused := s.usable(sess, OpLink, r.Network)
	if refused != nil {
		return *refused, nil
	}
	if n.Mode != config.ModeNAT {
		return fail(CodeInvalid, "a container joins a nat network: %q is bridged to the host's network, where baryon assigns no addresses", r.Network)
	}
	if !s.holds(sess, r.Network, n) {
		return fail(CodeDenied, "open network %q before linking containers to it", r.Network)
	}
	mac, err := net.ParseMAC(r.MAC)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
		return fail(CodeInvalid, "%q is not a unicast MAC address", r.MAC)
	}
	addr, err := netip.ParsePrefix(r.Addr)
	pre := netip.MustParsePrefix(n.Subnet)
	gw := n.Gateway()
	switch {
	case err != nil || addr.Bits() != pre.Bits() || !pre.Contains(addr.Addr()):
		return fail(CodeInvalid, "%q is not an address of network %q (%s)", r.Addr, r.Network, n.Subnet)
	case addr.Addr() == pre.Addr() || addr.Addr() == gw || addr.Addr() == lastAddr(pre):
		return fail(CodeInvalid, "%s is the network's own, not an address for a container", addr.Addr())
	case r.Gateway != gw.String():
		return fail(CodeInvalid, "the gateway of network %q is %s", r.Network, gw)
	}
	uid, actual := sess.cred.UID, ActualLink(sess.cred.UID, r.Name)

	s.opMu.Lock()
	defer s.opMu.Unlock()
	if !s.Sys.LinkExists(actual) {
		have, err := s.Sys.CountLinks(s.bridgesOf(sess))
		if err != nil {
			return fail(CodeUnavailable, "%v", err)
		}
		if have >= s.Policy.Limits.LinksPerUser {
			return fail(CodeLimit, "there are %d containers linked, the most there may be", have)
		}
	}
	ns, err := s.Sys.OpenNetns(r.PID)
	if err != nil {
		return fail(CodeInvalid, "the network namespace of process %d: %v", r.PID, err)
	}
	defer ns.Close()
	if uid != 0 && ns.OwnerUID != uid {
		// A container of root's (its namespace belongs to the initial user namespace) or of another user's.
		s.logf("uid %d pid %d: link refused: the namespace of process %d belongs to uid %d", uid, sess.cred.PID, r.PID, ns.OwnerUID)
		return fail(CodeDenied, "process %d is not in a container of yours", r.PID)
	}
	link := network.ContainerLink{
		HostIf: actual, Bridge: n.Bridge, PID: r.PID, NetnsFd: int(ns.File.Fd()), IfName: r.IfName, MAC: mac.String(), Addr: addr, Gateway: gw,
	}
	if err := s.Sys.EnsureContainerLink(link); err != nil {
		return fail(CodeUnavailable, "%v", err)
	}
	return Response{OK: true, Name: actual}, nil
}

// bridgesOf are the bridges of the nat networks the caller may use: where the links they make are counted.
func (s *Server) bridgesOf(sess *session) []string {
	var out []string
	for _, name := range s.names() {
		if n := s.Policy.Networks[name]; n.Mode == config.ModeNAT && s.Policy.Allowed(name, sess.cred, s.accounts()) {
			out = append(out, n.Bridge)
		}
	}
	return out
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	host := 32 - p.Bits()
	for i := 3; i >= 0 && host > 0; i-- {
		n := min(host, 8)
		b[i] |= byte(1<<n - 1)
		host -= n
	}
	return netip.AddrFrom4(b)
}
