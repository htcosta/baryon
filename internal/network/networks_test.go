package network

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/htcosta/baryon/internal/config"
)

// fakeHost records what would be done to the host.
type fakeHost struct {
	mu       sync.Mutex
	bridges  map[string]netip.Prefix
	taps     map[string]string // tap -> bridge
	links    []ContainerLink
	nat      []NATRule
	natCalls int
	failures map[string]error // method name -> error to return
}

func newFakeHost() *fakeHost {
	return &fakeHost{bridges: map[string]netip.Prefix{}, taps: map[string]string{}, failures: map[string]error{}}
}

func (h *fakeHost) EnsureBridge(name string, addr netip.Prefix) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.failures["EnsureBridge"]; err != nil {
		return false, err
	}
	_, existed := h.bridges[name]
	h.bridges[name] = addr
	return !existed, nil
}

func (h *fakeHost) CheckBridge(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.failures["CheckBridge"]; err != nil {
		return err
	}
	if _, ok := h.bridges[name]; !ok {
		return errors.New("bridge " + name + ": Link not found")
	}
	return nil
}

func (h *fakeHost) DeleteBridge(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.bridges, name)
	return nil
}

func (h *fakeHost) EnsureTap(name, bridge string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.failures["EnsureTap"]; err != nil {
		return err
	}
	h.taps[name] = bridge
	return nil
}

func (h *fakeHost) EnsureContainerLink(l ContainerLink) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.failures["EnsureContainerLink"]; err != nil {
		return err
	}
	h.links = append(h.links, l)
	return nil
}

func (h *fakeHost) DeleteTap(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.taps, name)
	return nil
}

func (h *fakeHost) SetNAT(rules []NATRule) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.natCalls++
	if err := h.failures["SetNAT"]; err != nil && len(rules) > 0 {
		return err
	}
	h.nat = rules
	return nil
}

// harness wires Networks to a fake host and loopback listeners.
type harness struct {
	*Networks
	host    *fakeHost
	dnsAddr string // where the (loopback) DNS listener of the last network is
	dhcp    []net.PacketConn
	logMu   sync.Mutex
	logs    []string
}

func newHarness(t *testing.T, nets map[string]config.Network) *harness {
	t.Helper()
	h := &harness{host: newFakeHost()}
	resolv := filepath.Join(t.TempDir(), "resolv.conf")
	os.WriteFile(resolv, []byte("nameserver 192.0.2.53\n"), 0o600)
	h.Networks = New(Config{
		Networks: nets, Dir: t.TempDir(), Host: h.host, ResolvConf: resolv,
		Logf: func(f string, a ...any) {
			h.logMu.Lock()
			h.logs = append(h.logs, strings.TrimSpace(f))
			h.logMu.Unlock()
		},
		ListenDHCP: func(string) (net.PacketConn, error) {
			c, err := net.ListenPacket("udp4", "127.0.0.1:0")
			h.dhcp = append(h.dhcp, c)
			return c, err
		},
		ListenDNS: func(netip.Addr) (net.PacketConn, net.Listener, error) {
			udp, tcp, addr := listenBoth(t)
			h.dnsAddr = addr
			return udp, tcp, nil
		},
		DNSAllow: func(netip.Addr) bool { return true },
	})
	t.Cleanup(h.Close)
	return h
}

var natNet = config.Network{Mode: config.ModeNAT, Subnet: "10.87.0.0/24", Bridge: "baryon0"}

func TestStartBringsANATNetworkUp(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()

	if got := h.host.bridges["baryon0"]; got.String() != "10.87.0.1/24" {
		t.Errorf("bridge address = %v, want the gateway with the prefix length", got)
	}
	if len(h.host.nat) != 1 || h.host.nat[0].Subnet.String() != "10.87.0.0/24" || h.host.nat[0].Bridge != "baryon0" {
		t.Errorf("nat = %+v", h.host.nat)
	}
	st := h.Statuses()
	if len(st) != 1 || !st[0].Up || st[0].Gateway != "10.87.0.1" || st[0].Domain != DefaultDomain {
		t.Errorf("status = %+v", st)
	}
}

func TestAttachGivesATapAndAStableAddress(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()

	a, err := h.Attach("default", "web", "52:54:00:00:00:01")
	if err != nil {
		t.Fatal(err)
	}
	if a.Tap != TapName("default", "web") || a.Addr.String() != "10.87.0.2" {
		t.Fatalf("attachment = %+v", a)
	}
	if h.host.taps[a.Tap] != "baryon0" {
		t.Errorf("tap is on %q, want baryon0", h.host.taps[a.Tap])
	}
	again, _ := h.Attach("default", "web", "52:54:00:00:00:01")
	if again != a {
		t.Errorf("second attach = %+v, want %+v", again, a)
	}

	// Stopping removes the tap but keeps the address; deleting gives it back.
	h.Detach("default", "web")
	if _, ok := h.host.taps[a.Tap]; ok {
		t.Error("tap survived Detach")
	}
	if addr, ok := h.Addr("default", "web"); !ok || addr != a.Addr {
		t.Errorf("address after detach = %v, %v", addr, ok)
	}
	h.Release("default", "web")
	if _, ok := h.Addr("default", "web"); ok {
		t.Error("address survived Release")
	}
}

func TestNamesResolveThroughTheRunningDNS(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()
	h.Attach("default", "web", "52:54:00:00:00:01")

	m := new(dns.Msg).SetQuestion("web.baryon.internal.", dns.TypeA)
	r, _, err := new(dns.Client).Exchange(m, h.dnsAddr)
	if err != nil || len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "10.87.0.2" {
		t.Fatalf("answer = %v, err %v", r, err)
	}
}

func TestUpstreamComesFromConfigOrResolvConf(t *testing.T) {
	custom := natNet
	custom.DNS = []string{"9.9.9.9"}
	h := newHarness(t, map[string]config.Network{"a": natNet, "b": func() config.Network { n := custom; n.Bridge = "baryon1"; n.Subnet = "10.89.0.0/24"; return n }()})
	if got := h.upstream(&netState{cfg: custom}); len(got) != 1 || got[0] != "9.9.9.9:53" {
		t.Errorf("configured upstream = %v", got)
	}
	st := &netState{cfg: natNet, pool: mustPool(t, "10.87.0.0/24", "")}
	if got := h.upstream(st); len(got) != 1 || got[0] != "192.0.2.53:53" {
		t.Errorf("resolv.conf upstream = %v", got)
	}
}

// With systemd-resolved /etc/resolv.conf names a stub on loopback; the real resolvers are in a file next to it.
func TestAStubResolverFallsBackToTheUpstreamsBehindIt(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"a": natNet})
	dir := t.TempDir()
	stub, real := filepath.Join(dir, "stub"), filepath.Join(dir, "real")
	os.WriteFile(stub, []byte("nameserver 127.0.0.53\n"), 0o644)
	os.WriteFile(real, []byte("nameserver 192.0.2.77\n"), 0o644)
	h.Networks.cfg.ResolvConf = stub
	st := &netState{cfg: natNet, pool: mustPool(t, "10.87.0.0/24", "")}

	if got := h.upstream(st); len(got) != 0 {
		t.Errorf("a file named in the configuration is not second-guessed: %v", got)
	}
	h.Networks.resolvFallbacks = []string{filepath.Join(dir, "missing"), real}
	if got := h.upstream(st); len(got) != 1 || got[0] != "192.0.2.77:53" {
		t.Errorf("upstream behind the stub = %v", got)
	}
}

func TestANetworkThatFailsIsUnavailableAndOthersAreUnaffected(t *testing.T) {
	other := config.Network{Mode: config.ModeNAT, Subnet: "10.89.0.0/24", Bridge: "baryon1"}
	h := newHarness(t, map[string]config.Network{"good": natNet, "bad": other})
	orig := h.host
	h.Networks.cfg.Host = hostFailingFor{orig, "baryon1"} // only "bad" fails, as without the capability
	h.Start()

	st := h.Statuses()
	if len(st) != 2 || st[0].Name != "bad" || st[0].Up || !strings.Contains(st[0].Error, "operation not permitted") || !st[1].Up {
		t.Fatalf("statuses = %+v", st)
	}
	if _, err := h.Attach("bad", "web", "52:54:00:00:00:01"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "operation not permitted") {
		t.Errorf("attach to a down network: %v", err)
	}
	if _, err := h.Attach("good", "web", "52:54:00:00:00:01"); err != nil {
		t.Errorf("attach to the working network: %v", err)
	}
	if len(orig.nat) != 1 || orig.nat[0].Bridge != "baryon0" {
		t.Errorf("only the working network is masqueraded, got %+v", orig.nat)
	}
}

// hostFailingFor makes EnsureBridge fail for one bridge, like a missing capability would.
type hostFailingFor struct {
	*fakeHost
	bridge string
}

func (h hostFailingFor) EnsureBridge(name string, addr netip.Prefix) (bool, error) {
	if name == h.bridge {
		return false, errors.New("create bridge " + name + ": operation not permitted")
	}
	return h.fakeHost.EnsureBridge(name, addr)
}

func TestNATFailureTakesTheNATNetworksDown(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.host.failures["SetNAT"] = errors.New("nftables: operation not permitted")
	h.Start()
	st := h.Statuses()
	if st[0].Up || !strings.Contains(st[0].Error, "nat:") {
		t.Fatalf("status = %+v", st[0])
	}
	if _, ok := h.host.bridges["baryon0"]; ok {
		t.Error("the bridge baryon created was left behind")
	}
}

func TestUnknownNetwork(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()
	if _, err := h.Attach("nope", "web", "52:54:00:00:00:01"); !errors.Is(err, ErrNoNetwork) {
		t.Errorf("err = %v", err)
	}
	if h.Has("nope") || !h.Has("default") {
		t.Error("Has is wrong")
	}
}

func TestBridgedNetworkOnlyAttachesTaps(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"lan": {Mode: config.ModeBridged, Bridge: "br0"}})
	h.host.bridges["br0"] = netip.Prefix{}
	h.Start()
	a, err := h.Attach("lan", "web", "52:54:00:00:00:01")
	if err != nil {
		t.Fatal(err)
	}
	if a.Addr.IsValid() || h.host.taps[a.Tap] != "br0" {
		t.Errorf("attachment = %+v, taps = %v", a, h.host.taps)
	}
	if h.host.natCalls != 0 || len(h.dhcp) != 0 {
		t.Error("a bridged network must not get NAT or DHCP from baryon")
	}
	h.Close()
	if _, ok := h.host.bridges["br0"]; !ok {
		t.Error("closing removed a bridge the admin made")
	}
}

func TestBridgedNetworkWithoutItsBridgeIsUnavailable(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"lan": {Mode: config.ModeBridged, Bridge: "br0"}})
	h.Start()
	if st := h.Statuses(); st[0].Up || !strings.Contains(st[0].Error, "br0") {
		t.Errorf("status = %+v", st[0])
	}
}

func TestCloseRemovesWhatBaryonMade(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()
	h.Close()
	if len(h.host.bridges) != 0 || len(h.host.nat) != 0 {
		t.Errorf("left behind: bridges %v, nat %v", h.host.bridges, h.host.nat)
	}
	h.Close() // closing twice is harmless
}

func TestAnExistingBridgeIsKeptOnClose(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.host.bridges["baryon0"] = netip.MustParsePrefix("10.87.0.1/24") // left by an earlier run
	h.Start()
	h.Close()
	if _, ok := h.host.bridges["baryon0"]; !ok {
		t.Error("removed a bridge it did not create")
	}
}

func TestLeasesSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Networks: map[string]config.Network{"default": natNet}, Dir: dir, Host: newFakeHost(),
		ListenDHCP: func(string) (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") },
		ListenDNS:  func(netip.Addr) (net.PacketConn, net.Listener, error) { u, tc, _ := listenBoth(t); return u, tc, nil },
		ResolvConf: filepath.Join(dir, "none")}
	n := New(cfg)
	n.Start()
	n.Attach("default", "web", "52:54:00:00:00:01")
	n.Attach("default", "db", "52:54:00:00:00:02")
	n.Close()

	n2 := New(cfg)
	n2.Start()
	defer n2.Close()
	if a, ok := n2.Addr("default", "db"); !ok || a.String() != "10.87.0.3" {
		t.Errorf("db = %v, %v after restart", a, ok)
	}
}

func TestPruneReleasesMissingInstances(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()
	h.Attach("default", "web", "52:54:00:00:00:01")
	h.Attach("default", "gone", "52:54:00:00:00:02")
	h.Prune(func(name string) bool { return name == "web" })
	if _, ok := h.Addr("default", "gone"); ok {
		t.Error("lease of a missing instance kept")
	}
	if _, ok := h.Addr("default", "web"); !ok {
		t.Error("lease of an existing instance dropped")
	}
}

func TestTapName(t *testing.T) {
	a, b := TapName("default", "web"), TapName("default", "db")
	if a == b || a != TapName("default", "web") {
		t.Errorf("names must be stable and distinct: %s %s", a, b)
	}
	long := TapName("default", strings.Repeat("x", 31))
	if len(a) > 15 || len(long) > 15 {
		t.Errorf("interface names are limited to 15 characters: %q %q", a, long)
	}
	if TapName("a", "b") == TapName("b", "a") {
		t.Error("network and instance must not be interchangeable")
	}
}

func TestNFTablesHelpers(t *testing.T) {
	if got := maskBytes(netip.MustParsePrefix("10.87.0.0/24")); string(got) != "\xff\xff\xff\x00" {
		t.Errorf("mask = %v", got)
	}
	if got := maskBytes(netip.MustParsePrefix("10.0.0.0/13")); string(got) != "\xff\xf8\x00\x00" {
		t.Errorf("mask = %v", got)
	}
	if got := ifnameBytes("baryon0"); string(got) != "baryon0\x00" {
		t.Errorf("ifname = %q", got)
	}
	if n := len(masqueradeExprs(NATRule{Subnet: netip.MustParsePrefix("10.87.0.0/24"), Bridge: "baryon0"})); n != 6 {
		t.Errorf("rule has %d expressions", n)
	}
}

func TestLeaveKeepsTheHostSideForGuestsThatKeepRunning(t *testing.T) {
	dir := t.TempDir()
	host := newFakeHost()
	cfg := Config{Networks: map[string]config.Network{"default": natNet}, Dir: dir, Host: host,
		ListenDHCP: func(string) (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") },
		ListenDNS:  func(netip.Addr) (net.PacketConn, net.Listener, error) { u, tc, _ := listenBoth(t); return u, tc, nil },
		ResolvConf: filepath.Join(dir, "none")}
	n := New(cfg)
	n.Start()
	att, err := n.Attach("default", "web", "52:54:00:00:00:01")
	if err != nil {
		t.Fatal(err)
	}
	n.Leave()
	if _, ok := host.bridges["baryon0"]; !ok || len(host.nat) == 0 {
		t.Fatalf("Leave removed the bridge or the NAT: bridges %v nat %v", host.bridges, host.nat)
	}
	if _, ok := host.taps[att.Tap]; !ok {
		t.Fatal("Leave removed a tap a running guest uses")
	}

	// The next daemon finds all of it, still the owner of the bridge it did not make itself.
	n2 := New(cfg)
	n2.Start()
	if a, ok := n2.Addr("default", "web"); !ok || a != att.Addr {
		t.Errorf("web = %v, %v, want %v", a, ok, att.Addr)
	}
	n2.Close()
	if len(host.bridges) != 0 || len(host.nat) != 0 {
		t.Errorf("a normal exit must clean up the bridge baryon made, even across a Leave: bridges %v nat %v", host.bridges, host.nat)
	}
}

func TestAContainerJoinsABridgeWithItsAddressRouteAndDNS(t *testing.T) {
	h := newHarness(t, map[string]config.Network{"default": natNet})
	h.Start()
	att, err := h.AttachContainer("default", "c1", "52:54:00:aa:bb:cc", 4242)
	if err != nil {
		t.Fatal(err)
	}
	if att.Addr.String() != "10.87.0.2" || att.Gateway.String() != "10.87.0.1" || att.Domain != DefaultDomain {
		t.Errorf("attachment = %+v", att)
	}
	if len(h.host.links) != 1 {
		t.Fatalf("links = %+v", h.host.links)
	}
	l := h.host.links[0]
	if l.PID != 4242 || l.Bridge != "baryon0" || l.IfName != "eth0" || l.MAC != "52:54:00:aa:bb:cc" ||
		l.Addr.String() != "10.87.0.2/24" || l.Gateway.String() != "10.87.0.1" || l.HostIf != TapName("default", "c1") {
		t.Errorf("link = %+v", l)
	}
	// Again (after a daemon restart): the same address, the link ensured once more.
	again, err := h.AttachContainer("default", "c1", "52:54:00:aa:bb:cc", 4242)
	if err != nil || again.Addr != att.Addr || len(h.host.links) != 2 {
		t.Errorf("again = %+v, %v, links %d", again, err, len(h.host.links))
	}
	// The name resolves through the same DNS as a VM's.
	if a, ok := h.Addr("default", "c1"); !ok || a != att.Addr {
		t.Errorf("the lease is not in the pool: %v, %v", a, ok)
	}
}

func TestAContainerCannotJoinABridgedNetworkOrAMissingOne(t *testing.T) {
	h := newHarness(t, map[string]config.Network{
		"default": natNet,
		"lan":     {Mode: config.ModeBridged, Bridge: "br0"},
	})
	h.host.bridges["br0"] = netip.MustParsePrefix("192.168.1.1/24")
	h.Start()
	if _, err := h.AttachContainer("lan", "c1", "52:54:00:aa:bb:cc", 1); err == nil || !strings.Contains(err.Error(), "bridged") {
		t.Errorf("bridged: %v", err)
	}
	if _, err := h.AttachContainer("nowhere", "c1", "52:54:00:aa:bb:cc", 1); err == nil {
		t.Error("an unknown network accepted")
	}
	h.host.failures["EnsureContainerLink"] = errors.New("operation not permitted")
	if _, err := h.AttachContainer("default", "c2", "52:54:00:aa:bb:dd", 1); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Errorf("a host failure must surface: %v", err)
	}
}
