package vm

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
)

// fakeNets records what the Manager asks of the network layer.
type fakeNets struct {
	mu        sync.Mutex
	known     map[string]bool
	attachErr error
	calls     []string
}

func (f *fakeNets) record(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.TrimSpace(strings.Join(strings.Fields(fmt.Sprintf(format, a...)), " ")))
}

func (f *fakeNets) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeNets) Has(name string) bool { return f.known[name] }

func (f *fakeNets) Attach(netName, inst, mac string) (network.Attachment, error) {
	f.record("attach %s %s %s", netName, inst, mac)
	if f.attachErr != nil {
		return network.Attachment{}, f.attachErr
	}
	return network.Attachment{Network: netName, Tap: "bntest0", Addr: netip.MustParseAddr("10.87.0.2")}, nil
}

func (f *fakeNets) Detach(netName, inst string)  { f.record("detach %s %s", netName, inst) }
func (f *fakeNets) Release(netName, inst string) { f.record("release %s %s", netName, inst) }
func (f *fakeNets) Addr(netName, inst string) (netip.Addr, bool) {
	return netip.MustParseAddr("10.87.0.2"), f.known[netName]
}

// addOn stores an instance on the given network.
func (e *env) addOn(t *testing.T, name, netName string) {
	t.Helper()
	inst := &instance.Instance{
		Spec: instance.Spec{Name: name, Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, Clone: instance.CloneFull, Network: netName},
		MAC:  "52:54:00:00:00:01", CreatedAt: time.Now().UTC(),
	}
	if err := e.m.store.Create(inst); err != nil {
		t.Fatal(err)
	}
	dir, _ := e.m.store.Dir(name)
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func withNets(t *testing.T, mode string) (*env, *fakeNets) {
	t.Helper()
	e := newEnv(t, mode)
	f := &fakeNets{known: map[string]bool{"default": true, "lab": true}}
	e.m.cfg.Networks = f
	return e, f
}

func TestStartOnABaryonNetworkGivesQEMUTheTap(t *testing.T) {
	e, nets := withNets(t, "")
	e.addOn(t, "web1", "lab")
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	if !strings.Contains(log, "tap,id=net0,ifname=bntest0,script=no,downscript=no") || strings.Contains(log, "user,id=") {
		t.Errorf("qemu arguments lack the tap NIC:\n%s", log)
	}
	if got := nets.log(); len(got) != 1 || got[0] != "attach lab web1 52:54:00:00:00:01" {
		t.Errorf("calls = %v", got)
	}
	if info, _ := e.m.Get("web1"); info.IP != "10.87.0.2" {
		t.Errorf("IP = %q, want the address from the network", info.IP)
	}
}

func TestTheTapIsRemovedWhenTheInstanceStops(t *testing.T) {
	e, nets := withNets(t, "")
	e.addOn(t, "web1", "lab")
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "detach", func() bool { return strings.Contains(strings.Join(nets.log(), ";"), "detach lab web1") })
}

func TestAFailedStartRemovesTheTap(t *testing.T) {
	e, nets := withNets(t, "fail-start")
	e.addOn(t, "web1", "lab")
	if err := e.m.Start(context.Background(), "web1"); err == nil {
		t.Fatal("start succeeded")
	}
	if got := strings.Join(nets.log(), ";"); !strings.Contains(got, "attach lab web1") || !strings.Contains(got, "detach lab web1") {
		t.Errorf("calls = %s", got)
	}
}

func TestStartFailsWithTheNetworksReasonAndRunsNothing(t *testing.T) {
	e, nets := withNets(t, "")
	nets.attachErr = errors.New("network is unavailable: lab: operation not permitted")
	e.addOn(t, "web1", "lab")
	err := e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("err = %v, want the network's reason", err)
	}
	if e.state(t, "web1") != StateStopped || e.fakeLogText() != "" {
		t.Error("QEMU must not run when the network could not be set up")
	}
	for _, c := range nets.log() {
		if strings.HasPrefix(c, "detach") {
			t.Errorf("nothing was attached, yet %q", c)
		}
	}
	// The user network still works.
	e.addOn(t, "web2", "user")
	if err := e.m.Start(context.Background(), "web2"); err != nil {
		t.Errorf("user network: %v", err)
	}
}

func TestStartingARunningInstanceDoesNotTouchItsTap(t *testing.T) {
	e, nets := withNets(t, "")
	e.addOn(t, "web1", "lab")
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Start(context.Background(), "web1"); !errors.Is(err, ErrRunning) {
		t.Fatalf("err = %v, want ErrRunning", err)
	}
	for _, c := range nets.log() {
		if strings.HasPrefix(c, "detach") {
			t.Errorf("a second start detached the running instance: %v", nets.log())
		}
	}
}

func TestInstancesWithoutANetworkUseQEMUsUserNetworking(t *testing.T) {
	e, nets := withNets(t, "")
	e.addOn(t, "old", "") // stored before networks existed
	if err := e.m.Start(context.Background(), "old"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.fakeLogText(), "user,id=net0") || len(nets.log()) != 0 {
		t.Errorf("log:\n%s\ncalls: %v", e.fakeLogText(), nets.log())
	}
}

func TestStartOnABaryonNetworkWithoutNetworkingFails(t *testing.T) {
	e := newEnv(t, "")
	e.addOn(t, "web1", "lab")
	if err := e.m.Start(context.Background(), "web1"); err == nil || !strings.Contains(err.Error(), "networking is not available") {
		t.Errorf("err = %v", err)
	}
}

func TestCreateChoosesTheNetwork(t *testing.T) {
	e, nets := withNets(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian")
	create := func(name, netName string) (*instance.Instance, error) {
		return e.m.Create(context.Background(), instance.Spec{Name: name, Image: "debian", Network: netName})
	}

	if i, err := create("a", ""); err != nil || i.Network != "default" {
		t.Errorf("default network: %+v, %v", i, err)
	}
	if i, err := create("b", "lab"); err != nil || i.Network != "lab" {
		t.Errorf("explicit network: %+v, %v", i, err)
	}
	if i, err := create("c", "user"); err != nil || i.Network != "user" {
		t.Errorf("user network: %+v, %v", i, err)
	}
	if _, err := create("d", "nope"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("unknown network: %v", err)
	}
	if _, err := e.m.store.Get("d"); err == nil {
		t.Error("a refused instance was stored")
	}

	nets.known = nil // a daemon without networks
	if i, err := create("e", ""); err != nil || i.Network != "user" {
		t.Errorf("without networks: %+v, %v", i, err)
	}
}

func TestDeleteReleasesTheAddress(t *testing.T) {
	e, nets := withNets(t, "")
	e.addOn(t, "web1", "lab")
	e.addOn(t, "web2", "user")
	if err := e.m.Delete("web1"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Delete("web2"); err != nil {
		t.Fatal(err)
	}
	if got := nets.log(); len(got) != 1 || got[0] != "release lab web1" {
		t.Errorf("calls = %v", got)
	}
}
