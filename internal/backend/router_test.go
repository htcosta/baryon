package backend

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/agent"
	"github.com/htcosta/bunk/internal/container"
	"github.com/htcosta/bunk/internal/engine"
	"github.com/htcosta/bunk/internal/engine/enginetest"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/network"
	"github.com/htcosta/bunk/internal/vm"
)

func setup(t *testing.T) (*Router, *enginetest.Engine) {
	t.Helper()
	e := enginetest.Start(t)
	root := t.TempDir()
	run := t.TempDir()
	r := &Router{
		VMs:        vm.New(vm.Config{StorageRoot: root, RuntimeDir: run, Accel: "tcg", Logf: t.Logf}),
		Containers: container.New(container.Config{StorageRoot: root, Engines: []string{"unix://" + e.Socket}, StopGrace: time.Second, Logf: t.Logf}),
		Store:      &instance.Store{Root: root},
		Nets:       network.New(network.Config{Dir: root}),
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.Close(ctx)
	})
	return r, e
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

// addVM stores a VM record directly: starting one needs QEMU, which these tests do not.
func addVM(t *testing.T, r *Router, name string) {
	t.Helper()
	err := r.Store.Create(&instance.Instance{
		Spec: instance.Spec{Name: name, Kind: instance.KindVM, Image: "x", Clone: instance.CloneFull, CPUs: 1, Memory: 128 * instance.MiB, Network: "user"},
		MAC:  "52:54:00:00:00:01", CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEachKindGoesToItsOwnManager(t *testing.T) {
	r, e := setup(t)
	addVM(t, r, "vm1")
	if _, err := r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx(t), "db1"); err != nil {
		t.Fatal(err)
	}
	if c, ok := e.Get("bunk-db1"); !ok || c.Status != "running" {
		t.Fatalf("the container was not started in the engine: %+v", c)
	}
	if i, err := r.Get("db1"); err != nil || i.State != vm.StateRunning || i.Kind != instance.KindContainer {
		t.Fatalf("get container: %+v %v", i, err)
	}
	if i, err := r.Get("vm1"); err != nil || i.State != vm.StateStopped || i.Kind != instance.KindVM {
		t.Fatalf("get vm: %+v %v", i, err)
	}
	if _, err := r.Stop(ctx(t), "vm1", false); !errors.Is(err, vm.ErrNotRunning) {
		t.Errorf("stop vm: %v", err)
	}
	if err := r.Delete("db1"); !errors.Is(err, vm.ErrRunning) {
		t.Errorf("delete running container: %v", err)
	}
	if _, err := r.Stop(ctx(t), "db1", false); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("db1"); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("vm1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Get("bunk-db1"); ok {
		t.Error("the container is still in the engine")
	}
}

func TestUpdateGoesByKind(t *testing.T) {
	r, _ := setup(t)
	addVM(t, r, "vm1")
	r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"})
	res, err := r.Update(ctx(t), "db1", instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "busybox", Env: []string{"A=b"}}, true)
	if err != nil || strings.Join(res.Changed, ",") != "image,env" {
		t.Fatalf("container: %+v %v", res, err)
	}
	res, err = r.Update(ctx(t), "vm1", instance.Spec{Name: "vm1", Kind: instance.KindVM, Image: "x", Clone: instance.CloneFull, CPUs: 2, Memory: 128 * instance.MiB, Network: "user"}, true)
	if err != nil || strings.Join(res.Changed, ",") != "cpus" {
		t.Fatalf("vm: %+v %v", res, err)
	}
}

func TestListMergesAndSorts(t *testing.T) {
	r, _ := setup(t)
	addVM(t, r, "m-vm")
	r.Create(ctx(t), instance.Spec{Name: "a-db", Kind: instance.KindContainer, Image: "alpine:3"})
	r.Create(ctx(t), instance.Spec{Name: "z-db", Kind: instance.KindContainer, Image: "alpine:3"})
	l, err := r.List()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, i := range l {
		names = append(names, i.Name)
	}
	if strings.Join(names, ",") != "a-db,m-vm,z-db" {
		t.Errorf("got %v", names)
	}
}

func TestUnknownNamesAreNotFoundEverywhere(t *testing.T) {
	r, _ := setup(t)
	c := ctx(t)
	checks := map[string]error{}
	_, checks["get"] = r.Get("nope")
	checks["start"] = r.Start(c, "nope")
	_, checks["stop"] = r.Stop(c, "nope", false)
	checks["delete"] = r.Delete("nope")
	_, checks["update"] = r.Update(c, "nope", instance.Spec{Name: "nope"}, false)
	_, checks["console"] = r.Console("nope", false)
	_, checks["dial"] = r.DialAgent(c, "nope", 0)
	checks["logs"] = r.Logs(c, "nope", engine.LogsOptions{}, nil, nil)
	for op, err := range checks {
		if !errors.Is(err, instance.ErrNotFound) {
			t.Errorf("%s: %v", op, err)
		}
	}
}

func TestOperationsThatDoNotApplyToTheKindSayWhatToUseInstead(t *testing.T) {
	r, _ := setup(t)
	addVM(t, r, "vm1")
	r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"})
	if _, err := r.Console("db1", true); !errors.Is(err, vm.ErrInvalid) || !strings.Contains(err.Error(), "bunk logs") {
		t.Errorf("console of a container: %v", err)
	}
	// A VM's logs are its serial console log: an instance that never ran has none, which is not an error.
	var vmLog bytes.Buffer
	if err := r.Logs(ctx(t), "vm1", engine.LogsOptions{Tail: -1}, &vmLog, nil); err != nil || vmLog.Len() != 0 {
		t.Errorf("logs of a VM: %q, %v", vmLog.String(), err)
	}
	if _, err := r.DialAgent(ctx(t), "vm1", 0); !errors.Is(err, vm.ErrNotRunning) {
		t.Errorf("exec in a stopped VM: %v", err)
	}
}

func TestExecAndLogsOfAContainer(t *testing.T) {
	r, _ := setup(t)
	r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"})
	if _, err := r.DialAgent(ctx(t), "db1", 0); !errors.Is(err, vm.ErrNotRunning) {
		t.Fatalf("stopped: %v", err)
	}
	r.Start(ctx(t), "db1")
	conn, err := r.DialAgent(ctx(t), "db1", time.Minute) // the wait is for guests; a container is there or it is not
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	exit, err := agent.Run(ctx(t), agent.NewStreamConn(conn), agent.Request{Argv: []string{"echo", "hi"}}, agent.IO{Stdout: &out})
	if err != nil || exit.Code != 0 || out.String() != "hi\n" {
		t.Fatalf("exec: %q %+v %v", out.String(), exit, err)
	}
	var so, se bytes.Buffer
	if err := r.Logs(ctx(t), "db1", engine.LogsOptions{Tail: -1}, &so, &se); err != nil || !strings.Contains(so.String(), "hello from bunk-db1") {
		t.Fatalf("logs: %q %v", so.String(), err)
	}
}

func TestSubscribeMergesBothManagersAndEndsOnCancel(t *testing.T) {
	r, _ := setup(t)
	ch, cancel := r.Subscribe()
	r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"})
	r.Start(ctx(t), "db1")
	r.Update(ctx(t), "db1", instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3", Autostart: true}, false)
	got := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for !got["started"] || !got["updated"] {
		select {
		case e := <-ch:
			got[e.Type] = true
		case <-deadline:
			t.Fatalf("saw only %v", got)
		}
	}
	cancel()
	cancel() // a second cancel is harmless
	select {
	case _, ok := <-ch:
		for ok { // drain what was buffered; the channel must then close
			_, ok = <-ch
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the channel did not close after cancel")
	}
}

func TestAutostartStartsContainers(t *testing.T) {
	r, e := setup(t)
	r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3", Autostart: true})
	r.StartAutostart(ctx(t))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c, ok := e.Get("bunk-db1"); ok && c.Status == "running" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the autostart container did not start")
}

func TestAContainerHasNoGraphicalConsole(t *testing.T) {
	r, _ := setup(t)
	r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"})
	if _, err := r.DialVNC(ctx(t), "db1"); !errors.Is(err, vm.ErrInvalid) || !strings.Contains(err.Error(), "bunk exec") {
		t.Errorf("got %v", err)
	}
	if _, err := r.DialVNC(ctx(t), "nope"); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestClosingStopsContainersAsWellAsVMsUnlessInstancesAreKept(t *testing.T) {
	for _, keep := range []bool{false, true} {
		r, e := setup(t)
		r.KeepVMs = keep
		if _, err := r.Create(ctx(t), instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3"}); err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx(t), "db1"); err != nil {
			t.Fatal(err)
		}
		r.Close(ctx(t))
		c, _ := e.Get("bunk-db1")
		if running := c.Status == "running"; running != keep {
			t.Errorf("keep_instances=%v: the container is %q after the daemon closed", keep, c.Status)
		}
	}
}
