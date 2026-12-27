package netd

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/network"
)

// fakeSystem is the host: it remembers what the helper asked it to make, and answers for the namespaces it was given.
type fakeSystem struct {
	mu      sync.Mutex
	bridges map[string]netip.Prefix
	taps    map[string]uint32 // name -> owner
	other   map[string]bool   // devices that are not taps
	links   map[string]network.ContainerLink
	nat     []network.NATRule
	netns   map[int]uint32 // pid -> owner of its namespace
	failBr  map[string]bool
	dhcp    map[string]string // the address of each DHCP socket handed out -> its interface
}

func newFake() *fakeSystem {
	return &fakeSystem{bridges: map[string]netip.Prefix{}, taps: map[string]uint32{}, other: map[string]bool{}, links: map[string]network.ContainerLink{}, netns: map[int]uint32{}, failBr: map[string]bool{}, dhcp: map[string]string{}}
}

// The fake is used by the server's goroutines and by the test: its state is read and written through these, under its lock.
func (f *fakeSystem) tapOwner(name string) (uint32, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.taps[name]
	return o, ok
}
func (f *fakeSystem) putTap(name string, owner uint32) {
	f.mu.Lock()
	f.taps[name] = owner
	f.mu.Unlock()
}
func (f *fakeSystem) putOther(name string) { f.mu.Lock(); f.other[name] = true; f.mu.Unlock() }
func (f *fakeSystem) putNetns(pid int, owner uint32) {
	f.mu.Lock()
	f.netns[pid] = owner
	f.mu.Unlock()
}
func (f *fakeSystem) failBridge(name string) { f.mu.Lock(); f.failBr[name] = true; f.mu.Unlock() }
func (f *fakeSystem) bridge(name string) netip.Prefix {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bridges[name]
}
func (f *fakeSystem) bridgeCount() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.bridges) }
func (f *fakeSystem) natRules() []network.NATRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]network.NATRule(nil), f.nat...)
}
func (f *fakeSystem) link(name string) network.ContainerLink {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.links[name]
}
func (f *fakeSystem) linkCount() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.links) }
func (f *fakeSystem) tapsNow() map[string]uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]uint32{}
	for k, v := range f.taps {
		out[k] = v
	}
	return out
}

func (f *fakeSystem) EnsureBridge(name string, addr netip.Prefix) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failBr[name] {
		return false, errors.New("no CAP_NET_ADMIN")
	}
	_, had := f.bridges[name]
	f.bridges[name] = addr
	return !had, nil
}
func (f *fakeSystem) CheckBridge(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failBr[name] {
		return errors.New("no such bridge")
	}
	return nil
}
func (f *fakeSystem) DeleteBridge(string) error { return nil }
func (f *fakeSystem) EnsureTap(name, bridge string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.bridges[bridge]; !ok && bridge != "br0" {
		return fmt.Errorf("bridge %s: not found", bridge)
	}
	if _, ok := f.taps[name]; !ok {
		f.taps[name] = 0 // made by root, until SetTapOwner
	}
	return nil
}
func (f *fakeSystem) DeleteTap(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.taps, name)
	return nil
}
func (f *fakeSystem) EnsureContainerLink(l network.ContainerLink) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l.NetnsFd <= 0 {
		return errors.New("a link must be made on a namespace that was checked, not on a pid")
	}
	f.links[l.HostIf] = l
	return nil
}
func (f *fakeSystem) SetNAT(r []network.NATRule) error {
	f.mu.Lock()
	f.nat = r
	f.mu.Unlock()
	return nil
}
func (f *fakeSystem) ListenDHCP(iface string) (net.PacketConn, error) {
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err == nil {
		f.mu.Lock()
		f.dhcp[c.LocalAddr().String()] = iface
		f.mu.Unlock()
	}
	return c, err
}
func (f *fakeSystem) OwnsDHCP(file *os.File, iface string) bool {
	c, err := net.FilePacketConn(file)
	if err != nil {
		return false
	}
	defer c.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dhcp[c.LocalAddr().String()] == iface
}
func (f *fakeSystem) ListenDNS(netip.Addr) (net.PacketConn, net.Listener, error) {
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	return u, l, err
}
func (f *fakeSystem) SetTapOwner(name string, uid, gid uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.taps[name]; !ok {
		return errors.New("no such tap")
	}
	f.taps[name] = uid
	return nil
}
func (f *fakeSystem) TapInfo(name string) (bool, bool, uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.other[name] {
		return true, false, 0
	}
	o, ok := f.taps[name]
	return ok, ok, o
}
func (f *fakeSystem) CountTaps(uid uint32) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, o := range f.taps {
		if o == uid {
			n++
		}
	}
	return n, nil
}
func (f *fakeSystem) CountLinks([]string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.links), nil
}
func (f *fakeSystem) LinkExists(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.links[name]
	return ok
}
func (f *fakeSystem) OpenNetns(pid int) (*Netns, error) {
	f.mu.Lock()
	owner, ok := f.netns[pid]
	f.mu.Unlock()
	if !ok {
		return nil, errors.New("no such process")
	}
	file, err := os.Open("/dev/null") // a descriptor, as the real one would give
	if err != nil {
		return nil, err
	}
	return &Netns{File: file, OwnerUID: owner}, nil
}

// harness is a helper listening on a socket, whose clients are given the credentials a test chooses.
type harness struct {
	t    *testing.T
	sock string
	sys  *fakeSystem
	srv  *Server

	mu    sync.Mutex
	cred  Cred
	logs  []string
	l     *net.UnixListener
	conns []*net.UnixConn
}

func start(t *testing.T, policy string) *harness {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "bnnd")
	if err != nil {
		dir = t.TempDir()
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p, err := ParsePolicy([]byte(policy))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, sock: filepath.Join(dir, "netd.sock"), sys: newFake()}
	h.serve(p)
	t.Cleanup(func() { h.l.Close() })
	return h
}

// serve starts a helper on the socket.
func (h *harness) serve(p *Policy) {
	h.t.Helper()
	srv := &Server{Policy: p, Sys: h.sys, Accounts: accounts, Logf: func(f string, a ...any) {
		h.mu.Lock()
		h.logs = append(h.logs, fmt.Sprintf(f, a...))
		h.mu.Unlock()
	}}
	srv.Setup()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: h.sock, Net: "unix"})
	if err != nil {
		h.t.Fatal(err)
	}
	h.srv, h.l = srv, l
	go func() {
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			h.mu.Lock()
			cred := h.cred
			h.conns = append(h.conns, c)
			h.mu.Unlock()
			go srv.ServeConn(c, cred)
		}
	}()
}

// restart ends the helper with its connections and starts another on the same host: what an upgrade does.
func (h *harness) restart() {
	h.t.Helper()
	h.l.Close() // removes the socket
	h.mu.Lock()
	for _, c := range h.conns {
		c.Close()
	}
	h.conns = nil
	h.mu.Unlock()
	h.serve(h.srv.Policy)
}

// as connects as the user.
func (h *harness) as(uid, gid uint32) *Client {
	h.t.Helper()
	h.mu.Lock()
	h.cred = Cred{UID: uid, GID: gid, PID: 4242}
	h.mu.Unlock()
	c, err := Dial(h.sock)
	if err != nil {
		h.t.Fatal(err)
	}
	c.uid = uid // the process of a test is not the user it is acting for
	h.t.Cleanup(func() { c.Close() })
	return c
}

func (h *harness) logged(substr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.logs {
		if strings.Contains(l, substr) {
			return true
		}
	}
	return false
}

const alice, bob = 1000, 1002

func call(c *Client, r Request) error { _, _, err := c.call(r); return err }

func TestSetupMakesTheBridgesAndTheNATOfThePolicy(t *testing.T) {
	h := start(t, goodPolicy)
	if got := h.sys.bridge("baryon0"); got.String() != "10.10.0.1/24" {
		t.Errorf("bridge baryon0 has %v", got)
	}
	if nat := h.sys.natRules(); len(nat) != 1 || nat[0].Bridge != "baryon0" || !nat[0].Isolated || nat[0].Subnet.String() != "10.10.0.0/24" {
		t.Errorf("nat rules: %+v (a bridged network has none)", nat)
	}
	if got := h.srv.Bridges(); len(got) != 1 || got[0] != "baryon0" {
		t.Errorf("bridges for the firewall: %v", got)
	}
}

func TestANetworkThatCannotBeMadeIsDownWithItsReason(t *testing.T) {
	p, _ := ParsePolicy([]byte(goodPolicy))
	sys := newFake()
	sys.failBridge("baryon0")
	srv := &Server{Policy: p, Sys: sys, Accounts: accounts}
	srv.Setup()
	r := srv.networks(&session{cred: Cred{UID: alice, GID: alice}})
	if len(r.Networks) != 1 || r.Networks[0].Up || !strings.Contains(r.Networks[0].Error, "CAP_NET_ADMIN") {
		t.Errorf("%+v", r.Networks)
	}
	if len(srv.Bridges()) != 0 {
		t.Error("a bridge that is not up must not be kept in the firewall")
	}
}

func TestEachUserSeesOnlyTheirNetworks(t *testing.T) {
	h := start(t, goodPolicy)
	nets, err := h.as(alice, alice).Networks()
	if err != nil || len(nets) != 1 || nets[0].Name != "default" || nets[0].Gateway != "10.10.0.1" || !nets[0].Up {
		t.Fatalf("alice: %+v %v", nets, err)
	}
	if nets, _ = h.as(bob, bob).Networks(); len(nets) != 1 || nets[0].Name != "lan" {
		t.Errorf("bob: %+v", nets)
	}
	if nets, _ = h.as(4000, 4000).Networks(); len(nets) != 0 {
		t.Errorf("a stranger: %+v", nets)
	}
	if nets, _ = h.as(0, 0).Networks(); len(nets) != 2 {
		t.Errorf("root: %+v", nets)
	}
}

func TestOpeningANetworkHandsOverItsSocketsAndIsExclusive(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	o, err := a.Open("default")
	if err != nil || o.DHCP == nil || o.DNSUDP == nil || o.DNSTCP == nil {
		t.Fatalf("%+v %v", o, err)
	}
	nets, _ := a.Networks()
	if nets[0].HeldBy != "you" {
		t.Errorf("held by %q", nets[0].HeldBy)
	}

	// carol is in the group of the network, and finds it taken
	c := h.as(1003, 1003)
	if _, err := c.Open("default"); !errors.Is(err, ErrBusy) {
		t.Errorf("a second user: %v", err)
	}
	if nets, _ := c.Networks(); nets[0].HeldBy != "another user" {
		t.Errorf("carol sees %q", nets[0].HeldBy)
	}
	// somebody who may not is told what a network that does not exist is told
	_, e1 := h.as(4000, 4000).Open("default")
	_, e2 := h.as(4000, 4000).Open("nonesuch")
	if !errors.Is(e1, ErrDenied) || !errors.Is(e2, ErrDenied) || strings.ReplaceAll(e1.Error(), "default", "X") != strings.ReplaceAll(e2.Error(), "nonesuch", "X") {
		t.Errorf("a refusal must not tell a network that is there from one that is not:\n  %v\n  %v", e1, e2)
	}

	// when the holder's connection ends, the network is free
	a.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := c.Open("default"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the network was never let go: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestATapIsTheCallersOwnAndNamedByTheHelper(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	host := a.Host()
	logical := network.TapName("default", "web1")

	if err := host.EnsureTap(logical, "baryon0"); err != nil {
		t.Fatal(err)
	}
	actual := host.ActualTap(logical)
	// what the helper says it made is what the daemon will tell QEMU to open: the two must agree
	if resp, _, err := a.call(Request{Op: OpTap, Network: "default", Name: logical}); err != nil || resp.Name != actual {
		t.Errorf("the helper made %q, the daemon expects %q (%v)", resp.Name, actual, err)
	}
	if owner, ok := h.sys.tapOwner(actual); !ok || owner != alice {
		t.Fatalf("taps: %v, want %s owned by %d", h.sys.tapsNow(), actual, alice)
	}
	if actual == logical || len(actual) != 12 {
		t.Errorf("the device is named by the helper: %s for %s", actual, logical)
	}
	// the same logical name of another user is another device
	if ActualTap(bob, logical) == actual || ActualTap(alice, logical) != actual {
		t.Error("names must be per user and stable")
	}
	if err := host.EnsureTap(logical, "baryon0"); err != nil {
		t.Errorf("again: %v", err)
	}
	if err := host.DeleteTap(logical); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.sys.tapOwner(actual); ok {
		t.Error("the tap is still there")
	}
	if err := host.DeleteTap(logical); err != nil {
		t.Errorf("deleting what is not there is not an error: %v", err)
	}
}

func TestTapRefusals(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	good := network.TapName("default", "web1")

	for name, req := range map[string]Request{
		"a name of the caller's choosing": {Op: OpTap, Network: "default", Name: "eth0"},
		"a name that is too long":         {Op: OpTap, Network: "default", Name: "bn" + strings.Repeat("a", 30)},
		"a bad name with the right look":  {Op: OpTap, Network: "default", Name: "bnZZZZZZZZZZ"},
	} {
		if err := call(a, req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := call(a, Request{Op: OpTap, Network: "lan", Name: good}); !errors.Is(err, ErrDenied) {
		t.Errorf("a network that is not alice's: %v", err)
	}
	// a network must be opened first: the exclusive use of it is what makes it the caller's
	if err := call(a, Request{Op: OpTap, Network: "default", Name: good}); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "open network") {
		t.Errorf("a tap on a network that is not held: %v", err)
	}
	if _, err := a.Open("default"); err != nil {
		t.Fatal(err)
	}
	if err := call(a, Request{Op: OpTap, Network: "default", Name: good}); err != nil {
		t.Fatal(err)
	}

	// a device of that name that is not alice's: the helper does not take it over
	h.sys.putOther(ActualTap(alice, "bn0000000000"))
	if err := call(a, Request{Op: OpTap, Network: "default", Name: "bn0000000000"}); !errors.Is(err, ErrDenied) {
		t.Errorf("a device that is not a tap: %v", err)
	}
	other := ActualTap(alice, "bn1111111111")
	h.sys.putTap(other, bob)
	if err := call(a, Request{Op: OpTap, Network: "default", Name: "bn1111111111"}); !errors.Is(err, ErrDenied) || h.sys.tapsNow()[other] != bob {
		t.Errorf("a tap of another user: %v (owner now %d)", err, h.sys.tapsNow()[other])
	}

	// the limit is per user (4 in this policy: one is made, one is bob's, one is not a tap)
	for i := 0; i < 8; i++ {
		err := call(a, Request{Op: OpTap, Network: "default", Name: fmt.Sprintf("bn%010x", i+100)})
		if i < 3 && err != nil {
			t.Fatalf("tap %d: %v", i, err)
		}
		if i >= 3 && !errors.Is(err, ErrLimit) {
			t.Fatalf("tap %d: %v, want the limit", i, err)
		}
	}
	// a tap that exists is not counted again
	if err := call(a, Request{Op: OpTap, Network: "default", Name: good}); err != nil {
		t.Errorf("the same tap again, at the limit: %v", err)
	}
}

func TestOnlyTheOwnerRemovesATap(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	a.Open("default")
	logical := network.TapName("default", "web1")
	call(a, Request{Op: OpTap, Network: "default", Name: logical})

	// bob asks for alice's logical name: it is his own device that would be named, so hers is out of his reach
	b := h.as(bob, bob)
	if err := call(b, Request{Op: OpUntap, Name: logical}); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.sys.tapOwner(ActualTap(alice, logical)); !ok {
		t.Fatal("bob removed alice's tap")
	}
	// a device that has the name his request derives to but is not his (made by something else): not removed
	h.sys.putTap(ActualTap(bob, "bn2222222222"), alice)
	if err := call(b, Request{Op: OpUntap, Name: "bn2222222222"}); !errors.Is(err, ErrDenied) {
		t.Errorf("a tap that is not his: %v", err)
	}
	if _, ok := h.sys.tapOwner(ActualTap(bob, "bn2222222222")); !ok {
		t.Error("a tap that was not bob's was removed")
	}
	// even by its real name, which is not a name he may use
	if err := call(b, Request{Op: OpUntap, Name: ActualTap(alice, logical)}); err != nil {
		t.Logf("the real name is not a logical one either way: %v", err)
	}
	if _, ok := h.sys.tapOwner(ActualTap(alice, logical)); !ok {
		t.Fatal("bob removed alice's tap by its real name")
	}
}

const (
	aliceMAC = "02:00:00:00:10:01"
)

func linkReq(name string, pid int, addr string) Request {
	return Request{Op: OpLink, Network: "default", Name: name, PID: pid, IfName: "eth0", MAC: aliceMAC, Addr: addr, Gateway: "10.10.0.1"}
}

func TestALinkNeedsAContainerOfTheCaller(t *testing.T) {
	h := start(t, goodPolicy)
	h.sys.putNetns(100, alice) // a rootless container of alice's: its namespace belongs to the user namespace she made
	h.sys.putNetns(101, bob)   // bob's
	h.sys.putNetns(102, 0)     // root's (the initial user namespace)
	a := h.as(alice, alice)
	name := network.TapName("default", "c1")
	if err := call(a, linkReq(name, 100, "10.10.0.5/24")); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "open network") {
		t.Fatalf("before the network is taken: %v", err)
	}
	a.Open("default")

	if err := call(a, linkReq(name, 100, "10.10.0.5/24")); err != nil {
		t.Fatalf("her own container: %v", err)
	}
	l := h.sys.link(ActualLink(alice, name))
	if l.Bridge != "baryon0" || l.Addr.String() != "10.10.0.5/24" || l.Gateway.String() != "10.10.0.1" || l.IfName != "eth0" || l.NetnsFd <= 0 || l.HostIf == name {
		t.Errorf("the link: %+v", l)
	}
	if err := call(a, linkReq(name, 100, "10.10.0.5/24")); err != nil {
		t.Errorf("again, as after a restart: %v", err)
	}

	for who, pid := range map[string]int{"another user's": 101, "root's": 102} {
		if err := call(a, linkReq(network.TapName("default", who), pid, "10.10.0.6/24")); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "not in a container of yours") {
			t.Errorf("%s container: %v", who, err)
		}
	}
	if !h.logged("belongs to uid 1002") || !h.logged("belongs to uid 0") {
		t.Errorf("the refusals are logged with whose it was: %v", h.logs)
	}
	if err := call(a, linkReq(network.TapName("default", "gone"), 999, "10.10.0.6/24")); !errors.Is(err, ErrInvalid) {
		t.Errorf("a process that is not there: %v", err)
	}
}

func TestRootMayLinkAnyContainerOfANetworkItHolds(t *testing.T) {
	h := start(t, goodPolicy)
	h.sys.putNetns(101, bob)
	r := h.as(0, 0)
	if _, err := r.Open("default"); err != nil {
		t.Fatal(err)
	}
	if err := call(r, linkReq(network.TapName("default", "c9"), 101, "10.10.0.9/24")); err != nil {
		t.Errorf("root: %v", err)
	}
}

func TestLinkRefusals(t *testing.T) {
	h := start(t, goodPolicy)
	h.sys.putNetns(100, alice)
	a := h.as(alice, alice)
	a.Open("default")
	n := network.TapName("default", "c1")
	bad := map[string]func(r *Request){
		"an address of another network": func(r *Request) { r.Addr = "10.11.0.5/24" },
		"the gateway's address":         func(r *Request) { r.Addr = "10.10.0.1/24" },
		"the network address":           func(r *Request) { r.Addr = "10.10.0.0/24" },
		"the broadcast address":         func(r *Request) { r.Addr = "10.10.0.255/24" },
		"another prefix length":         func(r *Request) { r.Addr = "10.10.0.5/16" },
		"no prefix":                     func(r *Request) { r.Addr = "10.10.0.5" },
		"another gateway":               func(r *Request) { r.Gateway = "10.10.0.2" },
		"a multicast MAC":               func(r *Request) { r.MAC = "01:00:5e:00:00:01" },
		"a MAC that is not one":         func(r *Request) { r.MAC = "zz" },
		"an interface name of 16":       func(r *Request) { r.IfName = "abcdefghijklmnop" },
		"an interface name with a dot":  func(r *Request) { r.IfName = "a.b" },
		"a negative pid":                func(r *Request) { r.PID = -1 },
		"a name of the caller's own":    func(r *Request) { r.Name = "veth0" },
	}
	for what, mod := range bad {
		r := linkReq(n, 100, "10.10.0.5/24")
		mod(&r)
		if err := call(a, r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if h.sys.linkCount() != 0 {
		t.Errorf("a refused request made %d links", h.sys.linkCount())
	}
	// a bridged network takes no containers
	b := h.as(bob, bob)
	r := linkReq(n, 101, "10.10.0.5/24")
	r.Network = "lan"
	if err := call(b, r); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bridged network: %v", err)
	}
	// the limit is 8 in this policy
	for i := 0; i < 12; i++ {
		err := call(a, linkReq(network.TapName("default", fmt.Sprintf("c%d", i+10)), 100, fmt.Sprintf("10.10.0.%d/24", 20+i)))
		if i < 8 && err != nil {
			t.Fatalf("link %d: %v", i, err)
		}
		if i >= 8 && !errors.Is(err, ErrLimit) {
			t.Fatalf("link %d: %v, want the limit", i, err)
		}
	}
	if err := call(a, linkReq(network.TapName("default", "c10"), 100, "10.10.0.20/24")); err != nil {
		t.Errorf("a link that exists is only reconnected, at the limit: %v", err)
	}
}

func TestUnknownRequests(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	for _, op := range []string{"", "shell", "nft", "exec", "delete"} {
		if err := call(a, Request{Op: op}); !errors.Is(err, ErrInvalid) {
			t.Errorf("op %q: %v", op, err)
		}
	}
}

// The daemon's own network code works unchanged on the helper's Host: the same Networks, with the sockets and the devices of the helper.
func TestNetworksRunsOnTheHelper(t *testing.T) {
	h := start(t, goodPolicy)
	c := h.as(alice, alice)
	host := c.Host()
	nets, err := c.Networks()
	if err != nil {
		t.Fatal(err)
	}
	_ = nets
	dir := t.TempDir()
	n := network.New(network.Config{
		Networks:   map[string]config.Network{"default": {Mode: "nat", Subnet: "10.10.0.0/24", Bridge: "baryon0"}},
		Dir:        dir,
		Host:       host,
		ListenDHCP: host.ListenDHCP,
		ListenDNS:  host.ListenDNS,
		DNSAllow:   func(netip.Addr) bool { return true },
		Logf:       t.Logf,
	})
	n.Start()
	defer n.Close()
	st := n.Statuses()
	if len(st) != 1 || !st[0].Up || st[0].Gateway != "10.10.0.1" {
		t.Fatalf("the network did not come up through the helper: %+v", st)
	}
	att, err := n.Attach("default", "web1", "52:54:00:00:00:01")
	if err != nil {
		t.Fatal(err)
	}
	want := ActualTap(alice, network.TapName("default", "web1"))
	if att.Tap != want || att.Addr.String() != "10.10.0.2" {
		t.Errorf("attachment %+v, want tap %s", att, want)
	}
	if owner, ok := h.sys.tapOwner(want); !ok || owner != alice {
		t.Errorf("taps: %v", h.sys.tapsNow())
	}
	n.Detach("default", "web1")
	if _, ok := h.sys.tapOwner(want); ok {
		t.Error("the tap outlived Detach")
	}
	h.sys.putNetns(100, alice)
	ca, err := n.AttachContainer("default", "c1", "02:00:00:00:10:02", 100)
	if err != nil || ca.Gateway.String() != "10.10.0.1" {
		t.Fatalf("a container through the helper: %+v %v", ca, err)
	}
	h.sys.putNetns(101, bob)
	if _, err := n.AttachContainer("default", "c2", "02:00:00:00:10:03", 101); !errors.Is(err, ErrDenied) {
		t.Errorf("another user's container: %v", err)
	}
	// leaving does not take down what the helper made
	if got := h.sys.bridgeCount(); got != 1 {
		t.Errorf("bridges: %d", got)
	}
}
