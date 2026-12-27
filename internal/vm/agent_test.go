package vm

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/agent"
	"github.com/htcosta/baryon/internal/instance"
)

// withAgent makes the Manager able to start instances with an agent: a stand-in agent binary
// and an openable stand-in for /dev/vhost-vsock.
func withAgent(t *testing.T, e *env) (binary string) {
	t.Helper()
	dir := t.TempDir()
	binary = filepath.Join(dir, "baryon")
	if err := os.WriteFile(binary, []byte("not really baryon"), 0o755); err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(dir, "vhost-vsock")
	if err := os.WriteFile(dev, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.m.cfg.AgentBinary = func() (string, error) { return binary, nil }
	e.m.cfg.VsockDevice = dev
	withVVFAT(e, true, new(atomic.Int32))
	return binary
}

// addAgent stores an instance with an agent (and optionally cloud-init data).
func (e *env) addAgent(t *testing.T, name string, ci *instance.CloudInit) string {
	t.Helper()
	dir := e.addWithCloudInit(t, name, ci)
	inst, err := e.m.store.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	inst.Agent = true
	if err := e.m.store.Save(inst); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInstanceWithAgentGetsAVsockDeviceAndTheInstallScript(t *testing.T) {
	e := newEnv(t, "")
	binary := withAgent(t, e)
	userData := "#cloud-config\nruncmd: [echo mine]\n"
	dir := e.addAgent(t, "web1", &instance.CloudInit{UserData: userData})
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.fakeLogText(), "-device vhost-vsock-pci,guest-cid=3") {
		t.Errorf("no vsock device:\n%s", e.fakeLogText())
	}
	seed := filepath.Join(dir, "seed")
	if b, _ := os.ReadFile(filepath.Join(seed, "vendor-data")); !strings.HasPrefix(string(b), "#!/bin/sh") || !strings.Contains(string(b), "systemctl enable --now baryon-agent.service") {
		t.Errorf("vendor-data = %q", b)
	}
	if got, err := os.Readlink(filepath.Join(seed, "baryon-agent")); err != nil || got != binary {
		t.Errorf("baryon-agent -> %q, %v; want %q", got, err, binary)
	}
	if b, _ := os.ReadFile(filepath.Join(seed, "user-data")); string(b) != userData {
		t.Errorf("the user's user-data was changed: %q", b) // the install is vendor-data so it cannot replace this
	}
}

func TestAgentWithoutAnyCloudInitStillGetsASeed(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	dir := e.addAgent(t, "web1", nil)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vendor-data", "meta-data", "user-data", "baryon-agent"} {
		if _, err := os.Lstat(filepath.Join(dir, "seed", f)); err != nil {
			t.Errorf("seed lacks %s: %v", f, err)
		}
	}
}

func TestInstanceWithoutAgentHasNeitherDeviceNorScript(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	e.addWithCloudInit(t, "web1", &instance.CloudInit{SSHKeys: []string{testKey}})
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	dir, _ := e.m.store.Dir("web1")
	if strings.Contains(e.fakeLogText(), "vsock") {
		t.Errorf("vsock device attached:\n%s", e.fakeLogText())
	}
	if _, err := os.Lstat(filepath.Join(dir, "seed", "vendor-data")); err == nil {
		t.Error("vendor-data written")
	}
}

func TestDisablingTheAgentRemovesItFromTheSeed(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	ci := &instance.CloudInit{SSHKeys: []string{testKey}} // keeps a seed attached once the agent is gone
	dir := e.addAgent(t, "web1", ci)
	ctx := context.Background()
	if err := e.m.Start(ctx, "web1"); err != nil {
		t.Fatal(err)
	}
	e.m.Stop(ctx, "web1", false)
	spec := instance.Spec{Name: "web1", Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, CloudInit: ci}
	if _, err := e.m.Update(ctx, "web1", spec, false); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Start(ctx, "web1"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vendor-data", "baryon-agent"} {
		if _, err := os.Lstat(filepath.Join(dir, "seed", f)); err == nil {
			t.Errorf("%s is still in the seed", f)
		}
	}
}

func TestContextIDsAreUniqueAmongRunningInstancesAndReused(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	ctx := context.Background()
	for _, n := range []string{"a1", "b1", "c1"} {
		e.addAgent(t, n, nil)
		if err := e.m.Start(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	cid := func(n string) uint32 {
		e.m.mu.Lock()
		defer e.m.mu.Unlock()
		return e.m.running[n].cid
	}
	if cid("a1") != 3 || cid("b1") != 4 || cid("c1") != 5 {
		t.Fatalf("cids = %d %d %d", cid("a1"), cid("b1"), cid("c1"))
	}
	if _, err := e.m.Stop(ctx, "b1", false); err != nil {
		t.Fatal(err)
	}
	e.addAgent(t, "d1", nil)
	if err := e.m.Start(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	if cid("d1") != 4 {
		t.Fatalf("the freed cid was not reused: %d", cid("d1"))
	}
}

func TestStartExplainsAHostWithoutVhostVsock(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	e.m.cfg.VsockDevice = filepath.Join(t.TempDir(), "missing")
	e.addAgent(t, "web1", nil)
	err := e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "modprobe vhost_vsock") || !strings.Contains(err.Error(), "agent: true") {
		t.Fatalf("got %v", err)
	}
	if e.state(t, "web1") != StateStopped {
		t.Error("the instance is not stopped after a refused start")
	}
	if strings.Contains(e.fakeLogText(), "qemu") || e.fakeLogText() != "" {
		t.Errorf("QEMU was started anyway:\n%s", e.fakeLogText())
	}
}

func TestARefusedStartDoesNotPrepareTheAgentBinary(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	e.m.cfg.VsockDevice = filepath.Join(t.TempDir(), "missing")
	var prepared atomic.Int32
	e.m.cfg.AgentBinary = func() (string, error) { prepared.Add(1); return "/x", nil }
	e.addAgent(t, "web1", nil)
	if err := e.m.Start(context.Background(), "web1"); err == nil {
		t.Fatal("start succeeded without the vsock device")
	}
	if prepared.Load() != 0 {
		t.Error("the agent binary was prepared (copied) although the start was going to be refused")
	}
}

func TestStartWithAgentNeedsAnAgentBinary(t *testing.T) {
	e := newEnv(t, "")
	e.addAgent(t, "web1", nil)
	if err := e.m.Start(context.Background(), "web1"); err == nil || !strings.Contains(err.Error(), "no agent binary") {
		t.Fatalf("got %v", err)
	}
	withAgent(t, e)
	e.m.cfg.AgentBinary = func() (string, error) { return "", errors.New("disk full") }
	if err := e.m.Start(context.Background(), "web1"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("got %v", err)
	}
}

func TestTogglingTheAgentNeedsARestart(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	e.addWithCloudInit(t, "web1", nil)
	ctx := context.Background()
	if err := e.m.Start(ctx, "web1"); err != nil {
		t.Fatal(err)
	}
	spec := instance.Spec{Name: "web1", Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, Agent: true}
	res, err := e.m.Update(ctx, "web1", spec, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changed) != 1 || res.Changed[0] != "agent" || !res.RestartRequired {
		t.Fatalf("got %+v", res)
	}
}

// agentDialer connects to an in-process agent, so the whole path above the vsock socket is real.
func agentDialer(srv *agent.Server) func(context.Context, uint32) (net.Conn, error) {
	return func(context.Context, uint32) (net.Conn, error) {
		c1, c2 := net.Pipe()
		go srv.ServeConn(agent.NewStreamConn(c2))
		return c1, nil
	}
}

func TestDialAgentReachesTheAgentOfTheRightGuest(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	var dialed atomic.Uint32
	srv := &agent.Server{}
	dial := agentDialer(srv)
	e.m.cfg.DialAgent = func(ctx context.Context, cid uint32) (net.Conn, error) {
		dialed.Store(cid)
		return dial(ctx, cid)
	}
	e.addAgent(t, "a1", nil)
	e.addAgent(t, "b1", nil)
	ctx := context.Background()
	for _, n := range []string{"a1", "b1"} {
		if err := e.m.Start(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := e.m.DialAgent(ctx, "b1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if dialed.Load() != 4 {
		t.Errorf("dialed cid %d, want b1's 4", dialed.Load())
	}
	var out strings.Builder
	exit, err := agent.Run(ctx, agent.NewStreamConn(conn), agent.Request{Argv: []string{"echo", "from the guest"}}, agent.IO{Stdout: &out})
	if err != nil || exit.Code != 0 || out.String() != "from the guest\n" {
		t.Fatalf("got %q %+v %v", out.String(), exit, err)
	}
}

func TestDialAgentRefusals(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	e.addAgent(t, "a1", nil)
	e.add(t, "plain", false, false)
	ctx := context.Background()
	if _, err := e.m.DialAgent(ctx, "a1", 0); !errors.Is(err, ErrNotRunning) {
		t.Errorf("stopped instance: %v", err)
	}
	if err := e.m.Start(ctx, "plain"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.DialAgent(ctx, "plain", 0); !errors.Is(err, ErrNoAgent) || !strings.Contains(err.Error(), "agent: true") {
		t.Errorf("instance without an agent: %v", err)
	}
	if _, err := e.m.DialAgent(ctx, "nope", 0); !errors.Is(err, instance.ErrNotFound) || errors.Is(err, ErrNotRunning) {
		t.Errorf("unknown instance: %v (it must not be reported as stopped)", err)
	}
}

func TestDialAgentWaitsForTheGuestToBoot(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	ok := agentDialer(&agent.Server{})
	var attempts atomic.Int32
	e.m.cfg.DialAgent = func(ctx context.Context, cid uint32) (net.Conn, error) {
		if attempts.Add(1) < 3 {
			return nil, errors.New("connection reset by peer")
		}
		return ok(ctx, cid)
	}
	e.addAgent(t, "a1", nil)
	ctx := context.Background()
	if err := e.m.Start(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	// Without waiting the first refusal is the answer, and it says what to look at.
	_, err := e.m.DialAgent(ctx, "a1", 0)
	if !errors.Is(err, ErrAgentUnreachable) || !strings.Contains(err.Error(), "does not answer") || !strings.Contains(err.Error(), "bn console a1") || !strings.Contains(err.Error(), "--wait") {
		t.Fatalf("got %v", err)
	}
	attempts.Store(0)
	conn, err := e.m.DialAgent(ctx, "a1", 10*time.Second)
	if err != nil {
		t.Fatalf("after waiting: %v (%d attempts)", err, attempts.Load())
	}
	conn.Close()
	if attempts.Load() != 3 {
		t.Errorf("%d attempts, want 3", attempts.Load())
	}
}

func TestDialAgentGivesUpWhenTheInstanceStops(t *testing.T) {
	e := newEnv(t, "")
	withAgent(t, e)
	e.m.cfg.DialAgent = func(context.Context, uint32) (net.Conn, error) { return nil, errors.New("connection reset by peer") }
	e.addAgent(t, "a1", nil)
	ctx := context.Background()
	if err := e.m.Start(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { _, err := e.m.DialAgent(ctx, "a1", time.Minute); res <- err }()
	time.Sleep(700 * time.Millisecond)
	e.m.Stop(ctx, "a1", true)
	select {
	case err := <-res:
		if !errors.Is(err, ErrNotRunning) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DialAgent kept waiting for an instance that is gone")
	}
}
