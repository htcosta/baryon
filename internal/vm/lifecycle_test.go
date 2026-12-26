package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stillRuns reports whether the child is alive: kill(pid, 0) also succeeds for a zombie, which is what a killed child
// is until it is waited for, so this asks wait4 without blocking instead. A child found dead is gone for good.
func stillRuns(c *exec.Cmd) bool {
	var ws syscall.WaitStatus
	wpid, err := syscall.Wait4(c.Process.Pid, &ws, syscall.WNOHANG, nil)
	return err == nil && wpid == 0
}

// stopping reports whether the instance's process has been told to stop.
func (e *env) stopping(name string) bool {
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	p := e.m.running[name]
	return p != nil && p.stopping.Load()
}

// Stop has nothing to kill while the networks, the TPM and the disks of a start are still being made. It used to find no
// pid, send nothing, and wait for an exit that never came (for ever, when the start then failed; until the guest ended
// by itself, when it went on): a daemon shutdown that hung on it.
func TestAStopWhileAStartIsBuildingTheVMMakesTheStartGiveUp(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	reached, release := make(chan struct{}), make(chan struct{})
	e.m.testBeforeLaunch = func() error { close(reached); <-release; return nil }

	startErr := make(chan error, 1)
	go func() { startErr <- e.m.Start(context.Background(), "web1") }()
	<-reached
	stopped := make(chan error, 1)
	go func() { _, err := e.m.Stop(context.Background(), "web1", false); stopped <- err }()
	waitFor(t, "the stop to be noted", func() bool { return e.stopping("web1") })
	close(release)

	select {
	case err := <-startErr:
		if err == nil || !strings.Contains(err.Error(), "stopped before QEMU was launched") {
			t.Errorf("the start must give up, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return: it waits for a start that has given up")
	}
	if e.m.isRunning("web1") {
		t.Error("the instance is still marked as running")
	}
	if log := e.fakeLogText(); log != "" {
		t.Errorf("QEMU was launched although the stop came first:\n%s", log)
	}
}

func TestAStopWhileAStartFailsForAnotherReasonDoesNotHang(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	reached, release := make(chan struct{}), make(chan struct{})
	e.m.testBeforeLaunch = func() error { close(reached); <-release; return errors.New("no disk space") }

	startErr := make(chan error, 1)
	go func() { startErr <- e.m.Start(context.Background(), "web1") }()
	<-reached
	stopped := make(chan error, 1)
	go func() { _, err := e.m.Stop(context.Background(), "web1", false); stopped <- err }()
	waitFor(t, "the stop to be noted", func() bool { return e.stopping("web1") })
	close(release)

	if err := <-startErr; err == nil || !strings.Contains(err.Error(), "no disk space") {
		t.Errorf("Start: %v", err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop waited for ever for a QEMU that was never launched")
	}
}

func TestAStopThatCanBeCancelledDoesNotWaitForAStartForEver(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	reached, release := make(chan struct{}), make(chan struct{})
	e.m.testBeforeLaunch = func() error { close(reached); <-release; return nil }
	go e.m.Start(context.Background(), "web1")
	<-reached
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res := make(chan error, 1)
	go func() { _, err := e.m.Stop(ctx, "web1", false); res <- err }()
	select {
	case err := <-res:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("want the context's error, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop ignored its context while a start was building the VM")
	}
}

// Delete looked at "is it running?" and later removed the directory; a Start in between made a QEMU of a deleted instance.
func TestAStartWhileTheInstanceIsBeingDeletedIsRefused(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	var startErr error
	e.m.testInDelete = func() { startErr = e.m.Start(context.Background(), "web1") }
	if err := e.m.Delete("web1"); err != nil {
		t.Fatal(err)
	}
	if startErr == nil || !strings.Contains(startErr.Error(), "being deleted") {
		t.Errorf("Start during Delete: %v", startErr)
	}
	if log := e.fakeLogText(); log != "" {
		t.Errorf("QEMU was launched for an instance that was being deleted:\n%s", log)
	}
	// and the name is usable again afterwards
	e.add(t, "web1", false, false)
	if err := e.m.Delete("web1"); err != nil {
		t.Errorf("the second delete: %v", err)
	}
}

// A pid kept after the process was reaped can belong to another process: the daemon must not signal it.
func TestKillDoesNotSignalAProcessItHasAlreadyReaped(t *testing.T) {
	victim := exec.Command("sleep", "30")
	if err := victim.Start(); err != nil {
		t.Skip("no sleep command:", err)
	}
	t.Cleanup(func() { victim.Process.Kill(); victim.Wait() })

	p := &proc{done: make(chan struct{})}
	p.pidv.Store(int32(victim.Process.Pid))
	close(p.done) // QEMU "exited": the pid now means nothing to this daemon
	p.kill()
	time.Sleep(100 * time.Millisecond)
	if !stillRuns(victim) {
		t.Fatal("a process of someone else was killed")
	}

	live := &proc{done: make(chan struct{})}
	live.pidv.Store(int32(victim.Process.Pid))
	live.kill()
	waitFor(t, "a running QEMU to be killed", func() bool { return !stillRuns(victim) })
}

func TestStopTPMKillsOnlyTheTPMOfThatInstance(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "tpm")
	os.MkdirAll(state, 0o700)
	// a stand-in for swtpm under any name: what identifies it is the state directory on its command line
	bin := filepath.Join(t.TempDir(), "mytpm")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := func(args ...string) *exec.Cmd {
		c := exec.Command("/bin/sh", append([]string{bin}, args...)...)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return c
	}
	alive := stillRuns

	otherDir := t.TempDir()
	other := start("socket", "--tpmstate", "dir="+filepath.Join(otherDir, "tpm")) // another instance's swtpm
	waitFor(t, "the stand-in's command line", func() bool { return isTPMOf(other.Process.Pid, otherDir) })
	stopTPM(other.Process.Pid, dir)
	time.Sleep(100 * time.Millisecond)
	if !alive(other) {
		t.Error("the TPM of another instance was killed")
	}
	unrelated := exec.Command("sleep", "30")
	unrelated.Start()
	t.Cleanup(func() { unrelated.Process.Kill(); unrelated.Wait() })
	stopTPM(unrelated.Process.Pid, dir)
	time.Sleep(100 * time.Millisecond)
	if !alive(unrelated) {
		t.Error("a process that does not use the instance's TPM state was killed")
	}

	mine := start("socket", "--tpm2", "--tpmstate", "dir="+state)
	// a forked child shows its parent's command line until it has exec'd: wait for the stand-in's own
	waitFor(t, "the stand-in's command line", func() bool { return isTPMOf(mine.Process.Pid, dir) })
	stopTPM(mine.Process.Pid, dir)
	waitFor(t, "the swtpm of the instance to be killed", func() bool { return !alive(mine) })
}

func TestLiveMonitorRefusesAnInstanceThatIsStillStarting(t *testing.T) {
	e := newEnv(t, "")
	if p, mon, err := e.m.liveMonitor("nothing"); p != nil || mon != nil || err != nil {
		t.Errorf("an instance that is not running: %v %v %v", p, mon, err)
	}
	e.m.mu.Lock()
	e.m.running["booting"] = &proc{name: "booting"} // QEMU not up: no monitor yet
	e.m.mu.Unlock()
	if _, _, err := e.m.liveMonitor("booting"); err == nil || !strings.Contains(err.Error(), "still starting") {
		t.Errorf("want a refusal that says it is still starting, got %v", err)
	}
	e.m.mu.Lock()
	delete(e.m.running, "booting")
	e.m.mu.Unlock()
}
