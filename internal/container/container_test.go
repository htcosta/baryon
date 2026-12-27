package container

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/agent"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/podman"
	"github.com/htcosta/baryon/internal/podman/podmantest"
	"github.com/htcosta/baryon/internal/vm"
)

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func setup(t *testing.T) (*Manager, *podmantest.Server) {
	t.Helper()
	e := podmantest.Start(t)
	m := New(Config{StorageRoot: t.TempDir(), Socket: "unix://" + e.Socket, StopGrace: 2 * time.Second, Logf: t.Logf})
	t.Cleanup(m.Close)
	return m, e
}

func spec(name string) instance.Spec {
	return instance.Spec{Name: name, Kind: instance.KindContainer, Image: "alpine:3", Command: []string{"sleep", "60"}, Env: []string{"A=b"}, CPUs: 2, Memory: 256 * instance.MiB}
}

func create(t *testing.T, m *Manager, name string) {
	t.Helper()
	if _, err := m.Create(ctx(t), spec(name)); err != nil {
		t.Fatal(err)
	}
}

func state(t *testing.T, m *Manager, name string) vm.State {
	t.Helper()
	i, err := m.Get(ctx(t), name)
	if err != nil {
		t.Fatal(err)
	}
	return i.State
}

func TestCreateValidatesAndRecordsWithoutTouchingPodman(t *testing.T) {
	m, e := setup(t)
	inst, err := m.Create(ctx(t), instance.Spec{Name: "web1", Image: "alpine:3"}) // kind is implied
	if err != nil || inst.Kind != instance.KindContainer || inst.CPUs != 0 || inst.Memory != 0 || inst.Network != instance.NetworkPodman {
		t.Fatalf("got %+v, %v", inst, err)
	}
	if len(e.CallsSnapshot()) != 0 {
		t.Errorf("Podman was contacted: %v", e.CallsSnapshot())
	}
	if _, err := m.Create(ctx(t), spec("web1")); !errors.Is(err, instance.ErrExists) {
		t.Errorf("duplicate: %v", err)
	}
	bad := spec("web2")
	bad.Kernel = "/k"
	if _, err := m.Create(ctx(t), bad); !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("a VM setting on a container: %v", err)
	}
	if st := state(t, m, "web1"); st != vm.StateStopped {
		t.Errorf("state = %s", st)
	}
}

func TestStartPullsCreatesAndStarts(t *testing.T) {
	m, e := setup(t)
	create(t, m, "web1")
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	c, ok := e.Get("baryon-web1")
	if !ok || c.Status != "running" || c.Image != "alpine:3" || strings.Join(c.Cmd, " ") != "sleep 60" || c.MemoryBytes != 256<<20 || c.NanoCPUs != 2e9 {
		t.Fatalf("Podman has %+v", c)
	}
	if c.Labels[LabelManaged] != "true" || c.Labels[LabelInstance] != "web1" || c.Labels[LabelSpec] == "" {
		t.Errorf("labels = %v", c.Labels)
	}
	i, _ := m.Get(ctx(t), "web1")
	if i.State != vm.StateRunning || i.PID == 0 {
		t.Errorf("info = %+v", i)
	}
	if err := m.Start(ctx(t), "web1"); !errors.Is(err, vm.ErrRunning) {
		t.Errorf("second start: %v", err)
	}
	var pulled bool
	for _, c := range e.CallsSnapshot() {
		pulled = pulled || c == "POST /images/pull"
	}
	if !pulled {
		t.Error("the missing image was not pulled")
	}
}

func TestStartDoesNotPullAnImagePodmanHas(t *testing.T) {
	m, e := setup(t)
	e.Local["alpine:3"] = true
	create(t, m, "web1")
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.CallsSnapshot() {
		if c == "POST /images/pull" {
			t.Fatal("pulled an image that was already there")
		}
	}
}

func TestStartWithAnImageThatCannotBePulled(t *testing.T) {
	m, _ := setup(t)
	s := spec("web1")
	s.Image = "nope/none:1"
	m.Create(ctx(t), s)
	err := m.Start(ctx(t), "web1")
	if err == nil || !strings.Contains(err.Error(), "requested access to the resource is denied") {
		t.Fatalf("got %v", err)
	}
	if state(t, m, "web1") != vm.StateStopped {
		t.Error("not stopped")
	}
}

func TestStopGracefullyForcefullyAndWhenStopped(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	if _, err := m.Stop(ctx(t), "web1", false); !errors.Is(err, vm.ErrNotRunning) {
		t.Fatalf("never started: %v", err)
	}
	m.Start(ctx(t), "web1")
	killed, err := m.Stop(ctx(t), "web1", false)
	if err != nil || killed || state(t, m, "web1") != vm.StateStopped {
		t.Fatalf("graceful: killed=%v err=%v state=%s", killed, err, state(t, m, "web1"))
	}
	if _, err := m.Stop(ctx(t), "web1", false); !errors.Is(err, vm.ErrNotRunning) {
		t.Errorf("already stopped: %v", err)
	}
	m.Start(ctx(t), "web1") // a stopped container starts again
	if killed, err := m.Stop(ctx(t), "web1", true); err != nil || !killed {
		t.Fatalf("force: killed=%v err=%v", killed, err)
	}
}

func TestAStoppedContainerIsReusedUnlessTheSpecChanged(t *testing.T) {
	m, e := setup(t)
	create(t, m, "web1")
	m.Start(ctx(t), "web1")
	first, _ := e.Get("baryon-web1")
	m.Stop(ctx(t), "web1", false)

	m.Start(ctx(t), "web1")
	if again, _ := e.Get("baryon-web1"); again.ID != first.ID {
		t.Fatal("an unchanged container was recreated")
	}
	m.Stop(ctx(t), "web1", false)

	s := spec("web1")
	s.Env = []string{"A=changed"}
	if _, err := m.Update(ctx(t), "web1", s, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	now, ok := e.Get("baryon-web1")
	if !ok || now.ID == first.ID || strings.Join(now.Env, ",") != "A=changed" {
		t.Fatalf("not recreated from the new spec: %+v", now)
	}
}

func TestDelete(t *testing.T) {
	m, e := setup(t)
	create(t, m, "web1")
	create(t, m, "neverstarted")
	m.Start(ctx(t), "web1")
	if err := m.Delete(ctx(t), "web1"); !errors.Is(err, vm.ErrRunning) {
		t.Fatalf("running: %v", err)
	}
	m.Stop(ctx(t), "web1", false)
	if err := m.Delete(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Get("baryon-web1"); ok {
		t.Error("the container is still in Podman")
	}
	if _, err := m.Get(ctx(t), "web1"); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("the record is still there: %v", err)
	}
	if err := m.Delete(ctx(t), "neverstarted"); err != nil {
		t.Errorf("a container that was never made: %v", err)
	}
}

func TestWithoutPodmanNothingWorksButThingsRecover(t *testing.T) {
	var up atomic.Bool
	e := podmantest.Start(t)
	m := New(Config{StorageRoot: t.TempDir(), Socket: "unix://" + e.Socket, Logf: t.Logf,
		Connect: func(c context.Context, ep string) (*podman.Client, error) {
			if !up.Load() {
				return nil, errors.New("nothing is listening")
			}
			return podman.Connect(c, ep)
		}})
	t.Cleanup(m.Close)
	create(t, m, "web1")

	if err := m.Start(ctx(t), "web1"); !errors.Is(err, ErrNoPodman) || !strings.Contains(err.Error(), "nothing is listening") {
		t.Fatalf("start: %v", err)
	}
	if st := state(t, m, "web1"); st != vm.StateUnknown {
		t.Errorf("state = %s: it cannot be known", st)
	}
	l, err := m.List(ctx(t))
	if err != nil || len(l) != 1 || l[0].State != vm.StateUnknown {
		t.Errorf("list: %+v %v", l, err)
	}
	if err := m.Delete(ctx(t), "web1"); !errors.Is(err, ErrNoPodman) {
		t.Errorf("delete: %v (the record must be kept: the container cannot be checked)", err)
	}
	if _, err := m.Get(ctx(t), "web1"); err != nil {
		t.Errorf("the record is gone: %v", err)
	}

	up.Store(true)
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatalf("after Podman appeared: %v", err)
	}
}

func TestListShowsEveryContainerInstanceWithItsState(t *testing.T) {
	m, e := setup(t)
	create(t, m, "a1")
	create(t, m, "b1")
	m.Start(ctx(t), "a1")
	e.Local["alpine:3"] = true
	m.store.Create(&instance.Instance{Spec: instance.Spec{Name: "vm1", Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB}}) // not ours
	l, err := m.List(ctx(t))
	if err != nil || len(l) != 2 {
		t.Fatalf("got %d, %v", len(l), err)
	}
	got := map[string]vm.State{}
	for _, i := range l {
		got[i.Name] = i.State
	}
	if got["a1"] != vm.StateRunning || got["b1"] != vm.StateStopped {
		t.Errorf("states = %v", got)
	}
}

func TestEventsDistinguishAStopFromACrash(t *testing.T) {
	m, e := setup(t)
	ch, cancel := m.Subscribe()
	defer cancel()
	create(t, m, "a1")
	create(t, m, "b1")
	create(t, m, "c1")
	for _, n := range []string{"a1", "b1", "c1"} {
		m.Start(ctx(t), n)
	}
	m.Stop(ctx(t), "a1", false)
	e.Crash("baryon-b1", 3)
	e.Crash("baryon-c1", 0)

	want := map[string]string{"a1": "stopped/stopped", "b1": "crashed/exit status 3", "c1": "stopped/exited"}
	got := map[string]string{}
	deadline := time.After(10 * time.Second)
	for len(got) < 3 {
		select {
		case ev := <-ch:
			if ev.Type == "started" {
				continue
			}
			got[ev.Instance] = ev.Type + "/" + ev.Detail
		case <-deadline:
			t.Fatalf("got only %v", got)
		}
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: %q, want %q", n, got[n], w)
		}
	}
}

func TestUpdate(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	m.Start(ctx(t), "web1")
	s := spec("web1")
	s.Image, s.Memory, s.Autostart = "busybox", 512*instance.MiB, true

	res, err := m.Update(ctx(t), "web1", s, true)
	if err != nil || !res.DryRun || strings.Join(res.Changed, ",") != "image,memory,autostart" || !res.RestartRequired {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if i, _ := m.Get(ctx(t), "web1"); i.Image != "alpine:3" {
		t.Fatal("a dry run changed the record")
	}
	res, err = m.Update(ctx(t), "web1", s, false)
	if err != nil || res.Info.Image != "busybox" || !res.RestartRequired {
		t.Fatalf("update: %+v %v", res, err)
	}
	if res, _ := m.Update(ctx(t), "web1", s, false); len(res.Changed) != 0 || res.RestartRequired {
		t.Errorf("an update that changes nothing: %+v", res)
	}
	// Only autostart changes: no restart needed.
	s.Autostart = false
	if res, _ := m.Update(ctx(t), "web1", s, false); strings.Join(res.Changed, ",") != "autostart" || res.RestartRequired {
		t.Errorf("autostart only: %+v", res)
	}
	bad := s
	bad.CloudInit = &instance.CloudInit{}
	if _, err := m.Update(ctx(t), "web1", bad, false); !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("a VM setting: %v", err)
	}
	vmKind := s
	vmKind.Kind = instance.KindVM
	if _, err := m.Update(ctx(t), "web1", vmKind, false); !errors.Is(err, vm.ErrInvalid) || !strings.Contains(err.Error(), "kind cannot change") {
		t.Errorf("a different kind: %v", err)
	}
	other := s
	other.Name = "other"
	if _, err := m.Update(ctx(t), "web1", other, false); !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("a different name: %v", err)
	}
}

func TestAutostart(t *testing.T) {
	m, e := setup(t)
	create(t, m, "a1")
	s := spec("b1")
	s.Autostart = true
	m.Create(ctx(t), s)
	m.StartAutostart(ctx(t))
	if c, ok := e.Get("baryon-b1"); !ok || c.Status != "running" {
		t.Errorf("b1: %+v %v", c, ok)
	}
	if _, ok := e.Get("baryon-a1"); ok {
		t.Error("a1 is not autostart")
	}
	m.StartAutostart(ctx(t)) // already running: no error, nothing logged as a failure
}

func TestLogs(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	var out, errb bytes.Buffer
	if err := m.Logs(ctx(t), "web1", podman.LogsOptions{Tail: -1}, &out, &errb); err != nil || out.Len() != 0 {
		t.Fatalf("never started: %q %v", out.String(), err)
	}
	m.Start(ctx(t), "web1")
	if err := m.Logs(ctx(t), "web1", podman.LogsOptions{Tail: -1}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if out.String() != "hello from baryon-web1\n" || errb.String() != "warning from baryon-web1\n" {
		t.Errorf("stdout %q stderr %q", out.String(), errb.String())
	}
	if err := m.Logs(ctx(t), "nope", podman.LogsOptions{}, &out, &errb); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestDialExec(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	if _, err := m.DialExec(ctx(t), "web1"); !errors.Is(err, vm.ErrNotRunning) {
		t.Fatalf("stopped: %v", err)
	}
	m.Start(ctx(t), "web1")
	conn, err := m.DialExec(ctx(t), "web1")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	exit, err := agent.Run(ctx(t), agent.NewStreamConn(conn), agent.Request{Argv: []string{"sh", "-c", "echo in the container; exit 2"}}, agent.IO{Stdout: &out})
	if err != nil || exit.Code != 2 || out.String() != "in the container\n" {
		t.Fatalf("got %q %+v %v", out.String(), exit, err)
	}
	if _, err := m.DialExec(ctx(t), "nope"); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestOtherKindsAreNotOurs(t *testing.T) {
	m, _ := setup(t)
	m.store.Create(&instance.Instance{Spec: instance.Spec{Name: "vm1", Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB}})
	if err := m.Start(ctx(t), "vm1"); !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("start: %v", err)
	}
	if _, err := m.Get(ctx(t), "vm1"); !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("get: %v", err)
	}
}

// The first thing a fresh manager does is often a start, and its event must not be lost to a
// subscription that is still being set up.
func TestTheEventOfTheVeryFirstStartIsNotMissed(t *testing.T) {
	for i := 0; i < 3; i++ {
		m, e := setup(t)
		e.SetEventsDelay(300 * time.Millisecond) // Podman is slow to take the subscription: the race, made certain
		ch, cancel := m.Subscribe()
		create(t, m, "a1")
		if err := m.Start(ctx(t), "a1"); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-ch:
			if ev.Type != "started" || ev.Instance != "a1" {
				t.Fatalf("round %d: got %+v", i, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the first start produced no event", i)
		}
		cancel()
	}
}

func TestStopAllStopsEveryRunningContainerAndLeavesTheRestAlone(t *testing.T) {
	m, e := setup(t)
	for _, n := range []string{"a", "b", "c"} {
		create(t, m, n)
	}
	m.Start(ctx(t), "a")
	m.Start(ctx(t), "b") // c was never started
	m.StopAll(ctx(t))
	for _, n := range []string{"a", "b", "c"} {
		if state(t, m, n) != vm.StateStopped {
			t.Errorf("%s is %s after StopAll", n, state(t, m, n))
		}
	}
	if c, ok := e.Get("baryon-a"); !ok || c.Status == "running" {
		t.Errorf("Podman still runs a: %+v", c)
	}
	m.StopAll(ctx(t)) // nothing running: no error, no hang
}

const dataVolume = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" // how Podman names an anonymous volume

// An image that declares VOLUME (a database) keeps its data in an anonymous volume. Changing the spec makes the
// container again, and the data has to go with it.
func TestRecreatingAContainerCarriesItsDataVolumesOver(t *testing.T) {
	m, e := setup(t)
	create(t, m, "db1")
	m.Start(ctx(t), "db1")
	m.Stop(ctx(t), "db1", false)
	e.SetAnonymousVolume("baryon-db1", dataVolume, "/var/lib/data")
	first, _ := e.Get("baryon-db1")

	s := spec("db1")
	s.Env = []string{"A=changed"}
	if _, err := m.Update(ctx(t), "db1", s, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx(t), "db1"); err != nil {
		t.Fatal(err)
	}
	now, _ := e.Get("baryon-db1")
	if now.ID == first.ID {
		t.Fatal("the container was not recreated")
	}
	if last := e.Removals[len(e.Removals)-1]; last != "baryon-db1 v=false" {
		t.Errorf("removal %q: the old container's volumes must not be deleted when it is recreated", last)
	}
	if !slices.Contains(now.Binds, dataVolume+":/var/lib/data") {
		t.Errorf("binds %v: the data volume was not given to the new container", now.Binds)
	}
}

func TestADataVolumeIsNotCarriedOverWhereTheSpecMountsSomethingElse(t *testing.T) {
	m, e := setup(t)
	create(t, m, "db1")
	m.Start(ctx(t), "db1")
	m.Stop(ctx(t), "db1", false)
	e.SetAnonymousVolume("baryon-db1", dataVolume, "/var/lib/data")
	e.SetAnonymousVolume("baryon-db1", "notanonymous", "/other") // a name Podman would not make: not touched

	s := spec("db1")
	s.Volumes = []string{"pgdata:/var/lib/data"}
	m.Update(ctx(t), "db1", s, false)
	if err := m.Start(ctx(t), "db1"); err != nil {
		t.Fatal(err)
	}
	now, _ := e.Get("baryon-db1")
	for _, b := range now.Binds {
		if strings.HasPrefix(b, dataVolume) || strings.HasPrefix(b, "notanonymous") {
			t.Errorf("bind %q must not be carried over: %v", b, now.Binds)
		}
	}
}

func TestDeletingAnInstanceStillDeletesItsVolumes(t *testing.T) {
	m, e := setup(t)
	create(t, m, "db1")
	m.Start(ctx(t), "db1")
	m.Stop(ctx(t), "db1", false)
	if err := m.Delete(ctx(t), "db1"); err != nil {
		t.Fatal(err)
	}
	if last := e.Removals[len(e.Removals)-1]; last != "baryon-db1 v=true" {
		t.Errorf("removal %q: deleting the instance deletes its anonymous volumes with it", last)
	}
}

func TestAContainerBaryonDidNotMakeIsNeverReplaced(t *testing.T) {
	m, e := setup(t)
	create(t, m, "web1")
	e.Containers["foreign"] = &podmantest.Container{ID: "foreign", Name: "baryon-web1", Image: "alpine:3", Status: "exited", Labels: map[string]string{"owner": "someone"}}
	err := m.Start(ctx(t), "web1")
	if err == nil || !strings.Contains(err.Error(), "baryon did not make it") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if _, ok := e.Get("baryon-web1"); !ok || len(e.Removals) != 0 {
		t.Error("the container of someone else was removed")
	}
}

// The limits are not baked into the container: a change is applied to the one that exists, and the container is not made again.
func TestALimitChangeIsAppliedAtStartWithoutRecreating(t *testing.T) {
	m, e := setup(t)
	create(t, m, "web1")
	m.Start(ctx(t), "web1")
	m.Stop(ctx(t), "web1", false)
	first, _ := e.Get("baryon-web1")

	s := spec("web1")
	s.Memory = 512 * instance.MiB
	s.CPUs = 4
	if _, err := m.Update(ctx(t), "web1", s, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	now, _ := e.Get("baryon-web1")
	if now.ID != first.ID || len(e.Removals) != 0 {
		t.Errorf("a change of limits recreated the container (removals %v)", e.Removals)
	}
	if now.MemoryBytes != int64(512*instance.MiB) || now.NanoCPUs != 4_000_000_000 {
		t.Errorf("limits not applied: memory %d, nanocpus %d", now.MemoryBytes, now.NanoCPUs)
	}
	// each limit on its own is enough
	m.Stop(ctx(t), "web1", false)
	s.CPUs = 1
	m.Update(ctx(t), "web1", s, false)
	m.Start(ctx(t), "web1")
	if now, _ = e.Get("baryon-web1"); now.NanoCPUs != 1_000_000_000 || now.MemoryBytes != int64(512*instance.MiB) {
		t.Errorf("a change of CPUs alone was not applied: memory %d, nanocpus %d", now.MemoryBytes, now.NanoCPUs)
	}
	m.Stop(ctx(t), "web1", false)
	s.Memory = 128 * instance.MiB
	m.Update(ctx(t), "web1", s, false)
	m.Start(ctx(t), "web1")
	if now, _ = e.Get("baryon-web1"); now.MemoryBytes != int64(128*instance.MiB) {
		t.Errorf("a change of memory alone was not applied: %d", now.MemoryBytes)
	}
}
