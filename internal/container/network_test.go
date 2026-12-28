package container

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

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/podman/podmantest"
	"github.com/htcosta/baryon/internal/vm"
)

// fakeNets stands in for baryon's networking: it records what the Manager asks and hands out 127.0.0.1 as the
// container's address, so a test can stand a service up where the container would be.
type fakeNets struct {
	mu       sync.Mutex
	attached []attach
	released []string
	fail     error
}

type attach struct {
	Network, Instance, MAC string
	PID                    int
}

func (f *fakeNets) Has(name string) bool { return name == "lab" }
func (f *fakeNets) Resolver(string) (netip.Addr, string, error) {
	return netip.MustParseAddr("10.87.0.1"), "baryon.internal", nil
}
func (f *fakeNets) AttachContainer(nw, inst, mac string, pid int) (network.ContainerAttachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return network.ContainerAttachment{}, f.fail
	}
	f.attached = append(f.attached, attach{nw, inst, mac, pid})
	return network.ContainerAttachment{Attachment: network.Attachment{Network: nw, Addr: netip.MustParseAddr("127.0.0.1")}}, nil
}
func (f *fakeNets) Release(nw, inst string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, nw+"/"+inst)
}
func (f *fakeNets) Addr(string, string) (netip.Addr, bool) {
	return netip.MustParseAddr("10.87.0.2"), true
}
func (f *fakeNets) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.attached) }

func setupNet(t *testing.T) (*Manager, *podmantest.Server, *fakeNets) {
	t.Helper()
	e := podmantest.Start(t)
	nets := &fakeNets{}
	m := New(Config{StorageRoot: t.TempDir(), Socket: "unix://" + e.Socket, StopGrace: 2 * time.Second, Networks: nets, Logf: t.Logf})
	t.Cleanup(m.Close)
	return m, e, nets
}

func netSpec(name string, ports ...string) instance.Spec {
	s := spec(name)
	s.Network, s.Ports = "lab", ports
	return s
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestAContainerOnAnUnknownNetworkIsRefused(t *testing.T) {
	m, _, _ := setupNet(t)
	s := netSpec("c1")
	s.Network = "nowhere"
	if _, err := m.Create(ctx(t), s); !errors.Is(err, vm.ErrInvalid) || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
	plain := New(Config{StorageRoot: t.TempDir(), Logf: t.Logf})
	defer plain.Close()
	if _, err := plain.Create(ctx(t), netSpec("c2")); !errors.Is(err, vm.ErrInvalid) {
		t.Fatalf("without networking: %v", err)
	}
}

func TestAContainerOnABaryonNetworkHasNoPodmanNetworkAndIsJoinedOnceItRuns(t *testing.T) {
	m, e, nets := setupNet(t)
	inst, err := m.Create(ctx(t), netSpec("c1"))
	if err != nil || inst.MAC == "" {
		t.Fatalf("%+v, %v: a container on a baryon network needs a MAC for its lease", inst, err)
	}
	if err := m.Start(ctx(t), "c1"); err != nil {
		t.Fatal(err)
	}
	c, _ := e.Get("baryon-c1")
	if c.NetworkMode != "none" {
		t.Errorf("network mode = %q: Podman must not give it a network of its own", c.NetworkMode)
	}
	dir, _ := m.store.Dir("c1")
	resolv := dir + "/resolv.conf"
	if len(c.Binds) != 1 || c.Binds[0] != resolv+":/etc/resolv.conf:ro,Z" {
		t.Errorf("binds = %v", c.Binds)
	}
	if b, _ := os.ReadFile(resolv); string(b) != "nameserver 10.87.0.1\nsearch baryon.internal\n" {
		t.Errorf("resolv.conf = %q", b)
	}
	if len(nets.attached) != 1 || nets.attached[0].PID != c.Pid || nets.attached[0].PID == 0 || nets.attached[0].MAC != inst.MAC || nets.attached[0].Instance != "c1" {
		t.Errorf("attached = %+v, container pid %d", nets.attached, c.Pid)
	}
	if info, _ := m.Get(ctx(t), "c1"); info.IP != "10.87.0.2" {
		t.Errorf("IP = %q", info.IP)
	}
}

func TestPortsOfAContainerOnABaryonNetworkAreRelayedByTheDaemonNotPodman(t *testing.T) {
	m, e, _ := setupNet(t)
	guest, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	go func() {
		for {
			c, err := guest.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); fmt.Fprintln(c, "hi from the container") }()
		}
	}()
	port := freePort(t)
	m.Create(ctx(t), netSpec("c1", fmt.Sprintf("%d:%d", port, guest.Addr().(*net.TCPAddr).Port)))
	if err := m.Start(ctx(t), "c1"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.Get("baryon-c1"); len(c.Ports) != 0 {
		t.Errorf("Podman was asked to publish %v on a container with no network of its own", c.Ports)
	}
	dial := func() (string, error) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
		if err != nil {
			return "", err
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, 100)
		n, _ := c.Read(b)
		return string(b[:n]), nil
	}
	if got, err := dial(); err != nil || got != "hi from the container\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	// Stopping closes the relay.
	if _, err := m.Stop(ctx(t), "c1", false); err != nil {
		t.Fatal(err)
	}
	// Not merely "the dial fails": the port was a temporary one, which anything on this machine may have taken since.
	if got, _ := dial(); got == "hi from the container\n" {
		t.Error("the port is still published after the container stopped")
	}
}

func TestAContainerThatCannotBeJoinedIsStoppedAndTheStartFails(t *testing.T) {
	m, e, nets := setupNet(t)
	nets.fail = errors.New("operation not permitted")
	m.Create(ctx(t), netSpec("c1"))
	err := m.Start(ctx(t), "c1")
	if err == nil || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("err = %v", err)
	}
	if c, _ := e.Get("baryon-c1"); c.Status == "running" {
		t.Error("a container with no network was left running")
	}
}

func TestDeletingAContainerGivesItsAddressBack(t *testing.T) {
	m, _, nets := setupNet(t)
	m.Create(ctx(t), netSpec("c1"))
	m.Start(ctx(t), "c1")
	m.Stop(ctx(t), "c1", false)
	if err := m.Delete(ctx(t), "c1"); err != nil {
		t.Fatal(err)
	}
	if len(nets.released) != 1 || nets.released[0] != "lab/c1" {
		t.Errorf("released = %v", nets.released)
	}
}

func TestAFreshDaemonJoinsRunningContainersToTheirNetworkAgain(t *testing.T) {
	m, e, nets := setupNet(t)
	m.Create(ctx(t), netSpec("c1"))
	m.Start(ctx(t), "c1")
	m.Create(ctx(t), spec("plain")) // on Podman's network: not touched
	m.Start(ctx(t), "plain")
	m.Create(ctx(t), netSpec("idle")) // not running: not touched
	before := nets.count()

	next := New(Config{StorageRoot: m.cfg.StorageRoot, Socket: m.cfg.Socket, Networks: nets, Logf: t.Logf})
	defer next.Close()
	next.Reattach(ctx(t))
	if got := nets.count() - before; got != 1 {
		t.Fatalf("%d containers were joined again, want only c1", got)
	}
	if last := nets.attached[len(nets.attached)-1]; last.Instance != "c1" {
		t.Errorf("joined %+v", last)
	}
	_ = e
}

func TestChangingTheNetworkRecreatesTheContainer(t *testing.T) {
	m, e, _ := setupNet(t)
	m.Create(ctx(t), spec("c1")) // Podman's own network
	m.Start(ctx(t), "c1")
	m.Stop(ctx(t), "c1", false)
	res, err := m.Update(ctx(t), "c1", netSpec("c1"), false)
	if err != nil || !strings.Contains(strings.Join(res.Changed, ","), "network") {
		t.Fatalf("%+v, %v", res, err)
	}
	if err := m.Start(ctx(t), "c1"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.Get("baryon-c1"); c.NetworkMode != "none" {
		t.Errorf("the container was not recreated for its new network: mode %q", c.NetworkMode)
	}
}

func TestStatsOfContainersRunningAndNot(t *testing.T) {
	m, _, _ := setupNet(t)
	m.Create(ctx(t), spec("run1"))
	m.Create(ctx(t), spec("idle1"))
	m.Start(ctx(t), "run1")
	stats, err := m.Stats(ctx(t))
	if err != nil || len(stats) != 2 {
		t.Fatalf("%+v, %v", stats, err)
	}
	by := map[string]vm.Stat{}
	for _, s := range stats {
		by[s.Name] = s
	}
	r, i := by["run1"], by["idle1"]
	if r.State != vm.StateRunning || r.MemBytes != 40<<20 || r.MemLimit != 256<<20 || !r.NetKnown || r.DiskWrite != 8192 || r.Kind != "container" {
		t.Errorf("running: %+v", r)
	}
	if i.State != vm.StateStopped || i.MemBytes != 0 || i.NetKnown {
		t.Errorf("idle: %+v", i)
	}
}

func TestNetDevReadsTheCountersOfOneInterface(t *testing.T) {
	proc := t.TempDir()
	os.MkdirAll(filepath.Join(proc, "7", "net"), 0o755)
	os.WriteFile(filepath.Join(proc, "7", "net", "dev"), []byte(`Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:     500       5    0    0    0     0          0         0      500       5    0    0    0     0       0          0
  eth0:    1234      12    0    0    0     0          0         0     5678      30    0    0    0     0       0          0
`), 0o644)
	if rx, tx, ok := netDev(proc, 7, "eth0"); !ok || rx != 1234 || tx != 5678 {
		t.Errorf("eth0 = %d %d %v", rx, tx, ok)
	}
	if _, _, ok := netDev(proc, 7, "eth9"); ok {
		t.Error("an interface that is not there")
	}
	if _, _, ok := netDev(proc, 8, "eth0"); ok {
		t.Error("a process that is not there")
	}
}

func TestLimitsOfARunningContainerChangeLive(t *testing.T) {
	m, e, _ := setupNet(t)
	m.Create(ctx(t), spec("c1")) // 2 CPUs, 256 MiB
	m.Start(ctx(t), "c1")
	s := spec("c1")
	s.CPUs, s.Memory = 4, 512*instance.MiB
	res, err := m.Update(ctx(t), "c1", s, false)
	if err != nil || strings.Join(res.Applied, ",") != "cpus,memory" || res.RestartRequired {
		t.Fatalf("%+v, %v", res, err)
	}
	if c, _ := e.Get("baryon-c1"); c.NanoCPUs != 4e9 || c.MemoryBytes != 512<<20 {
		t.Errorf("Podman has %d nano CPUs and %d bytes", c.NanoCPUs, c.MemoryBytes)
	}
	// A change that needs a new container still waits for a restart.
	s.Env = []string{"A=c"}
	if res, err := m.Update(ctx(t), "c1", s, false); err != nil || !res.RestartRequired {
		t.Errorf("env: %+v, %v", res, err)
	}
	// So does anything when the limit is being lifted: Podman read 0 as "unchanged".
	s.CPUs = 0
	if res, err := m.Update(ctx(t), "c1", s, false); err != nil || !res.RestartRequired || len(res.Applied) != 0 {
		t.Errorf("lifting the cpu limit: %+v, %v", res, err)
	}
}

// Podman can deliver the exit of a run after the next one has started: it must not close the new run's ports.
func TestALateExitEventLeavesTheNewRunAlone(t *testing.T) {
	m, e, _ := setupNet(t)
	ch, cancel := m.Subscribe()
	defer cancel()
	port := freePort(t)
	m.Create(ctx(t), netSpec("c1", fmt.Sprintf("%d:80", port)))
	m.Create(ctx(t), netSpec("c2"))
	for _, name := range []string{"c1", "c2"} {
		if err := m.Start(ctx(t), name); err != nil {
			t.Fatal(err)
		}
	}
	release := e.HoldExits()
	if _, err := m.Stop(ctx(t), "c1", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx(t), "c1"); err != nil {
		t.Fatal(err)
	}
	release()
	e.Crash("baryon-c2", 3) // events arrive in order: once this one is here, the late one has been handled
	deadline := time.After(10 * time.Second)
	for done := false; !done; {
		select {
		case ev := <-ch:
			if ev.Instance == "c1" && ev.Type != "started" {
				t.Errorf("the exit of the earlier run was reported as %s/%s", ev.Type, ev.Detail)
			}
			done = ev.Instance == "c2" && ev.Type == "crashed"
		case <-deadline:
			t.Fatal("no event for the crash")
		}
	}
	m.mu.Lock()
	_, open := m.fwds["c1"]
	m.mu.Unlock()
	if !open {
		t.Error("the late exit event closed the ports of the running container")
	}
}
