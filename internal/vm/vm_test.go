package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/image"
	"github.com/htcosta/baryon/internal/instance"
)

type env struct {
	m       *Manager
	storage string
	runtime string
	fakeLog string
}

// newEnv returns a Manager that runs the fake QEMU in the given mode.
func newEnv(t *testing.T, mode string) *env {
	t.Helper()
	e := &env{storage: t.TempDir(), runtime: shortDir(t), fakeLog: filepath.Join(t.TempDir(), "fake.log")}
	t.Setenv("BARYON_FAKE_QEMU", "1")
	t.Setenv("BARYON_FAKE_MODE", mode)
	t.Setenv("BARYON_FAKE_LOG", e.fakeLog)
	e.m = New(Config{StorageRoot: e.storage, RuntimeDir: e.runtime, QEMUBin: os.Args[0], Accel: "tcg", StopGrace: 2 * time.Second, Logf: t.Logf})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		e.m.Close(ctx)
	})
	return e
}

func (e *env) fakeLogText() string { b, _ := os.ReadFile(e.fakeLog); return string(b) }

// add stores an instance directly, with a placeholder disk, so Start can be tested without qemu-img.
func (e *env) add(t *testing.T, name string, iso, autostart bool) {
	t.Helper()
	inst := &instance.Instance{
		Spec: instance.Spec{Name: name, Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, Clone: instance.CloneFull, Autostart: autostart},
		MAC:  "52:54:00:00:00:01", CreatedAt: time.Now().UTC(),
	}
	if iso {
		inst.Image, inst.Clone, inst.ISO, inst.ISOAttached = "", "", "/isos/install.iso", true
	}
	if err := e.m.store.Create(inst); err != nil {
		t.Fatal(err)
	}
	dir, _ := e.m.store.Dir(name)
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) state(t *testing.T, name string) State {
	t.Helper()
	i, err := e.m.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	return i.State
}

func waitEvent(t *testing.T, ch <-chan Event, typ string) Event {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("subscription closed while waiting for %q", typ)
			}
			if e.Type == typ {
				return e
			}
		case <-timeout:
			t.Fatalf("no %q event within 10s", typ)
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartAndGracefulStop(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	events, cancel := e.m.Subscribe()
	defer cancel()

	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	info, _ := e.m.Get("web1")
	if info.State != StateRunning || info.PID == 0 {
		t.Fatalf("info = %+v", info)
	}
	waitEvent(t, events, "started")
	if _, err := os.Stat(filepath.Join(e.runtime, "instances", "web1", "qmp.sock")); err != nil {
		t.Errorf("runtime socket missing: %v", err)
	}

	killed, err := e.m.Stop(context.Background(), "web1", false)
	if err != nil || killed {
		t.Fatalf("Stop = killed %v, %v; want a graceful stop", killed, err)
	}
	waitEvent(t, events, "stopped")
	waitFor(t, "state stopped", func() bool { return e.state(t, "web1") == StateStopped })
	if _, err := os.Stat(filepath.Join(e.runtime, "instances", "web1")); !os.IsNotExist(err) {
		t.Error("the runtime directory must be removed once the instance stopped")
	}
}

func TestStartPassesTheSpecToQEMU(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	for _, want := range []string{"-name web1,process=baryon-web1", "-machine q35,accel=tcg", "-smp 1", "-m size=128M,slots=8,maxmem=", "mac=52:54:00:00:00:01", "disk.qcow2"} {
		if !strings.Contains(log, want) {
			t.Errorf("qemu arguments lack %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "readonly=on,file=") {
		t.Error("an instance without an ISO must not have a medium in its drive")
	}
}

func TestStopKillsAGuestThatIgnoresPowerdown(t *testing.T) {
	e := newEnv(t, "ignore-powerdown")
	e.m.cfg.StopGrace = 300 * time.Millisecond
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	start := time.Now()
	killed, err := e.m.Stop(context.Background(), "web1", false)
	if err != nil || !killed {
		t.Fatalf("Stop = killed %v, %v", killed, err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Error("the grace period was not honoured")
	}
	if e.state(t, "web1") != StateStopped {
		t.Error("still running after a kill")
	}
}

func TestForceStopKillsImmediately(t *testing.T) {
	e := newEnv(t, "ignore-powerdown")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	start := time.Now()
	killed, err := e.m.Stop(context.Background(), "web1", true)
	if err != nil || !killed || time.Since(start) > time.Second {
		t.Fatalf("Stop(force) = killed %v, %v after %v", killed, err, time.Since(start))
	}
	if strings.Contains(e.fakeLogText(), "system_powerdown") {
		t.Error("force must not ask the guest first")
	}
}

func TestStartTwiceAndDeleteWhileRunning(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Start(context.Background(), "web1"); !errors.Is(err, ErrRunning) {
		t.Errorf("second Start err = %v", err)
	}
	if err := e.m.Delete("web1"); !errors.Is(err, ErrRunning) {
		t.Errorf("Delete err = %v", err)
	}
	e.m.Stop(context.Background(), "web1", false)
	waitFor(t, "stopped", func() bool { return e.state(t, "web1") == StateStopped })
	if err := e.m.Delete("web1"); err != nil {
		t.Errorf("Delete after stop: %v", err)
	}
	if _, err := e.m.Stop(context.Background(), "web1", false); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Stop of a stopped instance err = %v", err)
	}
	if err := e.m.Start(context.Background(), "web1"); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("Start of a deleted instance err = %v", err)
	}
}

func TestCrashIsReported(t *testing.T) {
	e := newEnv(t, "crash")
	e.add(t, "web1", false, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	ev := waitEvent(t, events, "crashed")
	if !strings.Contains(ev.Detail, "exit status 3") {
		t.Errorf("detail = %q", ev.Detail)
	}
	waitFor(t, "state stopped", func() bool { return e.state(t, "web1") == StateStopped })
}

func TestGuestShutdownIsNotACrash(t *testing.T) {
	e := newEnv(t, "guest-shutdown")
	e.add(t, "web1", false, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	e.m.Start(context.Background(), "web1")
	ev := waitEvent(t, events, "stopped")
	if ev.Detail != "guest shut down" {
		t.Errorf("detail = %q", ev.Detail)
	}
}

func TestStartFailureReportsQEMUOutput(t *testing.T) {
	e := newEnv(t, "fail-start")
	e.add(t, "web1", false, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	err := e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "could not initialize kvm") {
		t.Fatalf("err = %v, want QEMU's own message", err)
	}
	if e.state(t, "web1") != StateStopped {
		t.Error("a failed start must leave the instance stopped")
	}
	select {
	case ev := <-events:
		t.Errorf("an abandoned start must not publish events, got %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
	// A failed start must not block the next attempt.
	t.Setenv("BARYON_FAKE_MODE", "")
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Errorf("retry after a failed start: %v", err)
	}
}

func TestISOIsEjectedOnTheFirstGuestReset(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "inst1", true, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	if err := e.m.Start(context.Background(), "inst1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.fakeLogText(), "media=cdrom,readonly=on,file=/isos/install.iso") {
		t.Fatalf("the ISO was not attached:\n%s", e.fakeLogText())
	}
	time.Sleep(200 * time.Millisecond)
	if i, _ := e.m.store.Get("inst1"); !i.ISOAttached {
		t.Fatal("the ISO must stay attached until the guest resets")
	}

	// The installer reboots the guest.
	p := e.m.running["inst1"]
	if err := p.mon.Load().Execute(context.Background(), "system_reset", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, "iso-ejected")
	log := e.fakeLogText()
	if !strings.Contains(log, "cmd: blockdev-open-tray") || !strings.Contains(log, "cmd: blockdev-remove-medium") {
		t.Errorf("the medium was not ejected over QMP:\n%s", log)
	}
	if i, _ := e.m.store.Get("inst1"); i.ISOAttached {
		t.Error("the ISO must be recorded as gone")
	}

	// A second reset must not eject again.
	before := strings.Count(e.fakeLogText(), "blockdev-remove-medium")
	p.mon.Load().Execute(context.Background(), "system_reset", nil, nil)
	waitEvent(t, events, "qmp")
	time.Sleep(200 * time.Millisecond)
	if after := strings.Count(e.fakeLogText(), "blockdev-remove-medium"); after != before {
		t.Errorf("ejected again on the second reset (%d -> %d)", before, after)
	}

	// After a restart the ISO is not attached any more.
	e.m.Stop(context.Background(), "inst1", false)
	waitFor(t, "stopped", func() bool { return e.state(t, "inst1") == StateStopped })
	os.Remove(e.fakeLog)
	if err := e.m.Start(context.Background(), "inst1"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.fakeLogText(), "readonly=on,file=") || strings.Contains(e.fakeLogText(), "once=d") {
		t.Errorf("the ISO came back after the install:\n%s", e.fakeLogText())
	}
}

func TestISOIsForgottenWhenTheInstallerPowersOff(t *testing.T) {
	e := newEnv(t, "guest-shutdown")
	e.add(t, "inst1", true, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	e.m.Start(context.Background(), "inst1")
	waitEvent(t, events, "stopped")
	if i, _ := e.m.store.Get("inst1"); i.ISOAttached {
		t.Error("an installer that powers off has finished: the next boot must not attach the ISO")
	}
}

func TestFailedEjectKeepsTheISOAttached(t *testing.T) {
	e := newEnv(t, "eject-fails")
	e.add(t, "inst1", true, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	e.m.Start(context.Background(), "inst1")
	e.m.running["inst1"].mon.Load().Execute(context.Background(), "system_reset", nil, nil)
	ev := waitEvent(t, events, "iso-eject-failed")
	if !strings.Contains(ev.Detail, "medium is locked") {
		t.Errorf("detail = %q", ev.Detail)
	}
	if i, _ := e.m.store.Get("inst1"); !i.ISOAttached {
		t.Error("the flag must not claim the ISO is gone when it is not")
	}
}

func TestStrayQEMUProcessIsRefused(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	runDir := e.m.runtimeDir("web1")
	os.MkdirAll(runDir, 0o750)
	// A QEMU that an earlier daemon started: same process name, pid file in the runtime dir.
	stray := exec.Command(os.Args[0], "-name", "web1,process=baryon-web1", "-pidfile", filepath.Join(runDir, "pid"),
		"-qmp", "unix:"+filepath.Join(runDir, "stray.sock")+",server=on,wait=off")
	if err := stray.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stray.Process.Kill(); stray.Wait() }()
	waitFor(t, "the stray's pid file", func() bool { _, err := os.Stat(filepath.Join(runDir, "pid")); return err == nil })

	err := e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "outside of this daemon") {
		t.Fatalf("err = %v", err)
	}
}

func TestStalePidFileOfADeadProcessIsIgnored(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	runDir := e.m.runtimeDir("web1")
	os.MkdirAll(runDir, 0o750)
	os.WriteFile(filepath.Join(runDir, "pid"), []byte("999999"), 0o644)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatalf("a leftover pid file of a dead process must not block the start: %v", err)
	}
}

func TestCloseStopsEverything(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "a", false, false)
	e.add(t, "b", false, false)
	e.m.Start(context.Background(), "a")
	e.m.Start(context.Background(), "b")
	e.m.Close(context.Background())
	for _, n := range []string{"a", "b"} {
		if e.state(t, n) != StateStopped {
			t.Errorf("%s still running after Close", n)
		}
	}
}

func TestAutostart(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "auto", false, true)
	e.add(t, "manual", false, false)
	e.m.StartAutostart(context.Background())
	if e.state(t, "auto") != StateRunning || e.state(t, "manual") != StateStopped {
		t.Errorf("auto=%s manual=%s", e.state(t, "auto"), e.state(t, "manual"))
	}
}

func TestListReportsState(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "a", false, false)
	e.add(t, "b", false, false)
	e.m.Start(context.Background(), "b")
	all, err := e.m.List()
	if err != nil || len(all) != 2 || all[0].State != StateStopped || all[1].State != StateRunning {
		t.Fatalf("List = %+v, %v", all, err)
	}
}

func TestSlowSubscriberDoesNotBlockTheManager(t *testing.T) {
	e := newEnv(t, "")
	_, cancel := e.m.Subscribe() // never read
	defer cancel()
	done := make(chan struct{})
	go func() {
		for range 500 {
			e.m.publish(Event{Type: "qmp"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("publish blocked on a slow subscriber")
	}
}

// --- Create, which needs a real qemu-img ---

func needQemuImg(t *testing.T, e *env) {
	t.Helper()
	bin := os.Getenv("QEMU_IMG")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("qemu-img"); err != nil {
			t.Skip("qemu-img not installed (set QEMU_IMG)")
		}
	}
	e.m.cfg.QEMUImg = disk.QemuImg{Bin: bin}
}

// seedImage puts a small golden image into the store the way `bn image pull` would.
func seedImage(t *testing.T, e *env, name string) {
	t.Helper()
	dir := filepath.Join(e.storage, "images", name, "abc123abc123")
	os.MkdirAll(dir, 0o755)
	if err := e.m.cfg.QEMUImg.Create(context.Background(), filepath.Join(dir, "disk.qcow2"), 8<<20); err != nil {
		t.Fatal(err)
	}
	meta, _ := yaml.Marshal(image.Meta{Name: name, Tag: "abc123abc123", FetchedAt: time.Now()})
	os.WriteFile(filepath.Join(dir, "image.yaml"), meta, 0o644)
}

func TestCreateFromImage(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	ctx := context.Background()

	full, err := e.m.Create(ctx, instance.Spec{Name: "full1", Image: "debian-13"})
	if err != nil {
		t.Fatal(err)
	}
	if full.Clone != instance.CloneFull || full.CPUs != 1 || full.ImageTag != "abc123abc123" || full.ISOAttached {
		t.Errorf("instance = %+v", full)
	}
	if len(strings.Split(full.MAC, ":")) != 6 || !strings.HasPrefix(full.MAC, "52:54:00:") {
		t.Errorf("mac = %q", full.MAC)
	}
	fullDisk := filepath.Join(e.storage, "instances", "full1", "disk.qcow2")
	if info, err := e.m.cfg.QEMUImg.Info(ctx, fullDisk); err != nil || info.BackingFile != "" {
		t.Errorf("a full clone must be independent: %+v, %v", info, err)
	}

	lin, err := e.m.Create(ctx, instance.Spec{Name: "lin1", Image: "debian-13", Clone: instance.CloneLinked, Disk: 16 * instance.MiB})
	if err != nil {
		t.Fatal(err)
	}
	info, err := e.m.cfg.QEMUImg.Info(ctx, filepath.Join(e.storage, "instances", "lin1", "disk.qcow2"))
	if err != nil || info.BackingFile == "" || info.VirtualSize != 16<<20 {
		t.Errorf("linked clone info = %+v, %v", info, err)
	}
	if lin.MAC == full.MAC {
		t.Error("instances must not share a MAC address")
	}
	if got, err := e.m.Get("lin1"); err != nil || got.State != StateStopped {
		t.Errorf("Get = %+v, %v", got, err)
	}
}

func TestCreateForISOInstall(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	iso := filepath.Join(t.TempDir(), "install.iso")
	os.WriteFile(iso, []byte("iso"), 0o644)
	inst, err := e.m.Create(context.Background(), instance.Spec{Name: "inst1", ISO: iso, Disk: 64 * instance.MiB})
	if err != nil {
		t.Fatal(err)
	}
	if !inst.ISOAttached || inst.Clone != "" || inst.ImageTag != "" {
		t.Errorf("instance = %+v", inst)
	}
	info, err := e.m.cfg.QEMUImg.Info(context.Background(), filepath.Join(e.storage, "instances", "inst1", "disk.qcow2"))
	if err != nil || info.VirtualSize != 64<<20 || info.BackingFile != "" {
		t.Errorf("an ISO install starts from an empty disk: %+v, %v", info, err)
	}
}

func TestCreateFailuresLeaveNothingBehind(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	ctx := context.Background()
	for name, tc := range map[string]struct {
		spec instance.Spec
		want string
	}{
		"missing image":  {instance.Spec{Name: "a", Image: "nope"}, "bn image pull nope"},
		"invalid spec":   {instance.Spec{Name: "Bad Name", Image: "debian-13"}, "name"},
		"missing iso":    {instance.Spec{Name: "b", ISO: "/does/not/exist.iso"}, "not a readable file"},
		"missing kernel": {instance.Spec{Name: "c", Kind: instance.KindMicroVM, Image: "debian-13", Kernel: "/no/kernel"}, "not a readable file"},
		"shrinking disk": {instance.Spec{Name: "d", Image: "debian-13", Disk: 1 * instance.MiB}, "smaller"},
	} {
		if _, err := e.m.Create(ctx, tc.spec); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if all, _ := e.m.List(); len(all) != 0 {
		t.Errorf("failed creates left instances behind: %v", all)
	}
	if ents, _ := os.ReadDir(filepath.Join(e.storage, "instances")); len(ents) != 0 {
		t.Errorf("failed creates left directories behind: %v", ents)
	}
}

func TestCreateRefusesADuplicateWithoutTouchingTheOriginal(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	first, err := e.m.Create(context.Background(), instance.Spec{Name: "web1", Image: "debian-13"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Create(context.Background(), instance.Spec{Name: "web1", Image: "debian-13", CPUs: 8}); !errors.Is(err, instance.ErrExists) {
		t.Fatalf("err = %v, want ErrExists", err)
	}
	got, _ := e.m.Get("web1")
	if got.MAC != first.MAC || got.CPUs != 1 {
		t.Errorf("the original was modified: %+v", got.Instance)
	}
	if _, err := os.Stat(filepath.Join(e.storage, "instances", "web1", "disk.qcow2")); err != nil {
		t.Errorf("the original's disk is gone: %v", err)
	}
}
