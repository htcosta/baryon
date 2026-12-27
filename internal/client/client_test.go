package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/api"
	"github.com/htcosta/baryon/internal/api/apitest"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/vm"
)

func start(t *testing.T) (*Client, *apitest.Backend, context.CancelFunc, string) {
	t.Helper()
	d := t.TempDir()
	if len(d) > 60 {
		var err error
		if d, err = os.MkdirTemp("/dev/shm", "bncl"); err != nil {
			t.Skip("no short dir for a unix socket")
		}
		t.Cleanup(func() { os.RemoveAll(d) })
	}
	sock := filepath.Join(d, "baryon.sock")
	l, err := api.Listen(sock, "")
	if err != nil {
		t.Fatal(err)
	}
	b := apitest.New()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { (&api.Server{Backend: b, Version: "9.9.9"}).Serve(ctx, l); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(func() { cancel() })
	return New(sock), b, stop, sock
}

func TestRoundTrip(t *testing.T) {
	c, _, _, _ := start(t)
	ctx := context.Background()
	if v, err := c.Version(ctx); err != nil || v != "9.9.9" {
		t.Fatalf("Version = %q, %v", v, err)
	}
	info, err := c.Create(ctx, instance.Spec{Name: "web1", Image: "debian-13", CPUs: 2, Memory: 2 * instance.GiB, Disk: 20 * instance.GiB, Clone: instance.CloneLinked})
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "web1" || info.CPUs != 2 || info.Memory != 2*instance.GiB || info.Disk != 20*instance.GiB || info.Clone != instance.CloneLinked || info.State != vm.StateStopped {
		t.Errorf("created = %+v", info.Instance)
	}
	if info.MAC == "" || info.CreatedAt.IsZero() {
		t.Errorf("server-side fields did not survive the round trip: %+v", info.Instance)
	}

	started, err := c.Start(ctx, "web1")
	if err != nil || started.State != vm.StateRunning || started.PID == 0 {
		t.Fatalf("Start = %+v, %v", started, err)
	}
	if all, err := c.List(ctx); err != nil || len(all) != 1 || all[0].State != vm.StateRunning {
		t.Fatalf("List = %v, %v", all, err)
	}
	if got, err := c.Get(ctx, "web1"); err != nil || got.State != vm.StateRunning {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if killed, err := c.Stop(ctx, "web1", false); err != nil || killed {
		t.Fatalf("Stop = %v, %v", killed, err)
	}
	if err := c.Delete(ctx, "web1"); err != nil {
		t.Fatal(err)
	}
	if all, _ := c.List(ctx); len(all) != 0 {
		t.Errorf("List after delete = %v", all)
	}
}

func TestStopReportsAKill(t *testing.T) {
	c, b, _, _ := start(t)
	c.Create(context.Background(), instance.Spec{Name: "a", Image: "x"})
	c.Start(context.Background(), "a")
	b.KillOnStop = true
	if killed, err := c.Stop(context.Background(), "a", false); err != nil || !killed {
		t.Errorf("Stop = %v, %v; want killed", killed, err)
	}
	c.Start(context.Background(), "a")
	if killed, _ := c.Stop(context.Background(), "a", true); !killed {
		t.Error("force must be reported as a kill")
	}
	if calls := b.CallsSnapshot(); !contains(calls, "Stop a force=true") {
		t.Errorf("force was not sent to the backend: %v", calls)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestErrorsCarryStatusAndMessage(t *testing.T) {
	c, _, _, _ := start(t)
	ctx := context.Background()
	c.Create(ctx, instance.Spec{Name: "a", Image: "x"})
	for name, tc := range map[string]struct {
		err    func() error
		status int
		msg    string
	}{
		"get missing":     {func() error { _, err := c.Get(ctx, "nope"); return err }, 404, "nope"},
		"duplicate":       {func() error { _, err := c.Create(ctx, instance.Spec{Name: "a", Image: "x"}); return err }, 409, "already exists"},
		"invalid":         {func() error { _, err := c.Create(ctx, instance.Spec{Name: "BAD", Image: "x"}); return err }, 400, "name"},
		"stop stopped":    {func() error { _, err := c.Stop(ctx, "a", false); return err }, 409, "not running"},
		"delete absent":   {func() error { return c.Delete(ctx, "nope") }, 404, "nope"},
		"name with slash": {func() error { _, err := c.Get(ctx, "a/../b"); return err }, 404, ""},
	} {
		err := tc.err()
		var ce *Error
		if !errors.As(err, &ce) || ce.Status != tc.status || !strings.Contains(ce.Message, tc.msg) {
			t.Errorf("%s: err = %v, want status %d containing %q", name, err, tc.status, tc.msg)
		}
	}
}

func TestEventsInOrderAndCleanEnd(t *testing.T) {
	c, b, _, _ := start(t)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for b.Subscribers() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	for i, typ := range []string{"started", "qmp", "iso-ejected", "stopped"} {
		b.Publish(vm.Event{Instance: "web1", Type: typ, Detail: string(rune('a' + i))})
	}
	for i, typ := range []string{"started", "qmp", "iso-ejected", "stopped"} {
		select {
		case e := <-s.C:
			if e.Type != typ || e.Instance != "web1" || e.Detail != string(rune('a'+i)) {
				t.Errorf("event %d = %+v, want type %s", i, e, typ)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("event %d (%s) never arrived", i, typ)
		}
	}
	cancel()
	select {
	case _, ok := <-s.C:
		if ok {
			t.Error("unexpected extra event")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end after cancel")
	}
	if err := s.Err(); err != nil {
		t.Errorf("a canceled stream is a normal end, got %v", err)
	}
}

func TestEventsEndWhenTheDaemonStops(t *testing.T) {
	c, _, stop, _ := start(t)
	s, err := c.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case _, ok := <-s.C:
		if ok {
			t.Error("unexpected event")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end when the daemon stopped")
	}
}

func TestNoDaemon(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "missing.sock"))
	_, err := c.List(context.Background())
	if err == nil || !strings.Contains(err.Error(), "is it running") {
		t.Errorf("err = %v, want a hint that the daemon may not be running", err)
	}
	if _, err := c.Events(context.Background()); err == nil || !strings.Contains(err.Error(), "is it running") {
		t.Errorf("Events err = %v", err)
	}
	if err := c.WaitReady(context.Background(), 300*time.Millisecond); err == nil {
		t.Error("WaitReady must give up")
	}
}

func TestWaitReady(t *testing.T) {
	c, _, _, _ := start(t)
	if err := c.WaitReady(context.Background(), 5*time.Second); err != nil {
		t.Fatal(err)
	}
}
