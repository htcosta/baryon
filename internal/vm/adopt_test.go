package vm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// successor returns a Manager over the same storage and runtime directories as e's: the daemon that
// starts after the first one is gone.
func (e *env) successor(t *testing.T) *Manager {
	t.Helper()
	m := New(Config{StorageRoot: e.storage, RuntimeDir: e.runtime, QEMUBin: os.Args[0], Accel: "tcg", StopGrace: 2 * time.Second, Logf: t.Logf})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Close(ctx)
	})
	return m
}

func TestARunningInstanceIsTakenOverByTheNextDaemon(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	before, _ := e.m.Get("web1")
	e.m.Release() // the first daemon exits, its guest does not

	if _, err := os.Stat(e.m.runtimeDir("web1")); err != nil {
		t.Fatalf("Release removed the runtime directory: %v", err)
	}
	if err := syscall.Kill(before.PID, 0); err != nil {
		t.Fatalf("Release stopped the guest: %v", err)
	}

	next := e.successor(t)
	events, cancel := next.Subscribe()
	defer cancel()
	if got := next.Adopt(context.Background()); len(got) != 1 || got[0] != "web1" {
		t.Fatalf("adopted %v", got)
	}
	waitEvent(t, events, "adopted")
	after, err := next.Get("web1")
	if err != nil || after.State != StateRunning || after.PID != before.PID {
		t.Fatalf("after = %+v, %v; want running with pid %d", after, err, before.PID)
	}

	// The console works again (its history is gone, what comes now is live)...
	s, err := next.Console("web1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Write([]byte("hello\n"))
	read(t, s, "echo: hello")

	// ...and so does stopping: the guest powers down through the monitor and its exit is noticed
	// although it is not this daemon's child.
	killed, err := next.Stop(context.Background(), "web1", false)
	if err != nil || killed {
		t.Fatalf("Stop = %v, %v", killed, err)
	}
	ev := waitEvent(t, events, "stopped")
	if ev.Instance != "web1" {
		t.Errorf("event = %+v", ev)
	}
	if got, _ := next.Get("web1"); got.State != StateStopped {
		t.Errorf("state = %s", got.State)
	}
	if _, err := os.Stat(next.runtimeDir("web1")); !os.IsNotExist(err) {
		t.Errorf("the runtime directory was left behind: %v", err)
	}
}

func TestTheFirstDaemonLeavesAnAdoptedInstanceAlone(t *testing.T) {
	// When the guest later exits, the daemon that let go of it must not clean up the runtime directory
	// the new one is using, nor report events for it.
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	events, cancel := e.m.Subscribe()
	defer cancel()
	e.m.Release()
	next := e.successor(t)
	next.Adopt(context.Background())
	if _, err := next.Stop(context.Background(), "web1", true); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Errorf("the first daemon reported %+v after it let go", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestAnAdoptedGuestThatDiesIsReported(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	pid, _ := e.m.Get("web1")
	e.m.Release()
	next := e.successor(t)
	events, cancel := next.Subscribe()
	defer cancel()
	next.Adopt(context.Background())

	syscall.Kill(pid.PID, syscall.SIGKILL)
	ev := waitEvent(t, events, "stopped")
	if ev.Detail != "exited" {
		t.Errorf("detail = %q: there is no exit status to say more", ev.Detail)
	}
	waitFor(t, "the state to be stopped", func() bool { return next.isRunning("web1") == false })
	// It can be started again: nothing of the old process is left in the way.
	if err := next.Start(context.Background(), "web1"); err != nil {
		t.Fatalf("restart: %v", err)
	}
}

func TestNothingIsAdoptedWhenNothingIsRunning(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	runDir := e.m.runtimeDir("web1")
	os.MkdirAll(runDir, 0o750)
	os.WriteFile(filepath.Join(runDir, "pid"), []byte("999999"), 0o644) // a dead process
	if got := e.m.Adopt(context.Background()); len(got) != 0 {
		t.Fatalf("adopted %v", got)
	}
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatalf("a stale pid file must not stop a start: %v", err)
	}
}

func TestAProcessWhoseMonitorCannotBeReachedIsLeftAlone(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	runDir := e.m.runtimeDir("web1")
	os.MkdirAll(runDir, 0o750)
	// Looks like our QEMU (name, pid file) but has no qmp.sock to talk to.
	stray := exec.Command(os.Args[0], "-name", "web1,process=baryon-web1", "-pidfile", filepath.Join(runDir, "pid"),
		"-qmp", "unix:"+filepath.Join(runDir, "other.sock")+",server=on,wait=off")
	if err := stray.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stray.Process.Kill(); stray.Wait() }()
	waitFor(t, "the pid file", func() bool { _, err := os.Stat(filepath.Join(runDir, "pid")); return err == nil })

	e.m.testQMPTimeout = 500 * time.Millisecond
	if got := e.m.Adopt(context.Background()); len(got) != 0 {
		t.Fatalf("adopted %v", got)
	}
	if err := syscall.Kill(stray.Process.Pid, 0); err != nil {
		t.Fatalf("a process we could not take over was killed: %v", err)
	}
	if e.m.isRunning("web1") {
		t.Error("it is recorded as running")
	}
}

func TestTheVsockAddressSurvivesATakeover(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	runDir := e.m.runtimeDir("web1")
	os.MkdirAll(runDir, 0o750)
	if err := writeRunState(runDir, runState{CID: 42}); err != nil {
		t.Fatal(err)
	}
	if got := readRunState(runDir); got.CID != 42 {
		t.Fatalf("read back %+v", got)
	}
	if got := readRunState(filepath.Join(runDir, "missing")); got.CID != 0 {
		t.Fatalf("a missing file must read as defaults, got %+v", got)
	}
}

// An exiting QEMU has an empty command line and shows as a zombie while its other threads still hold its files. A
// daemon that took it for gone would finish its shutdown with the guest still there.
func TestAnAdoptedProcessIsGoneOnlyWithItsLastThread(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), leaderExitsEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	gone, err := watchExit(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(stat), ") Z ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first thread did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-gone:
		t.Fatal("reported gone while its other threads run")
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("never reported gone")
	}
}
