//go:build integration

package vm

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

// TestRealQEMUIsTakenOverByTheNextDaemon starts a real guest, lets the first Manager go (the daemon
// exits, or crashes: either way QEMU keeps running), and has a second one take it over: console input
// reaches the guest, and a graceful stop through the new daemon powers it down.
func TestRealQEMUIsTakenOverByTheNextDaemon(t *testing.T) {
	m, storage := realManager(t)
	goldenWithKernel(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"), needEnv(t, "BARYON_QEMU_IMG"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "adopt1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked, CPUs: 2, Memory: instance.GiB}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "adopt1"); err != nil {
		t.Fatal(err)
	}
	consoleUntil(t, m, "adopt1", "login:", 10*time.Minute)
	before, _ := m.Get("adopt1")
	m.Release()

	next := New(m.cfg)
	t.Cleanup(func() { next.Stop(context.Background(), "adopt1", true) })
	events, cancel := next.Subscribe()
	defer cancel()
	if got := next.Adopt(ctx); len(got) != 1 {
		t.Fatalf("adopted %v", got)
	}
	after, _ := next.Get("adopt1")
	if after.State != StateRunning || after.PID != before.PID {
		t.Fatalf("after = %+v, before pid %d", after, before.PID)
	}

	// The guest is alive and answers through the console the new daemon opened.
	s, err := next.Console("adopt1", false)
	if err != nil {
		t.Fatal(err)
	}
	s.Write([]byte("\r"))
	var seen strings.Builder
	timeout := time.After(60 * time.Second)
	for !strings.Contains(seen.String(), "login:") {
		select {
		case b, ok := <-s.Out():
			if !ok {
				t.Fatalf("console ended: %v", s.Err())
			}
			seen.Write(b)
		case <-timeout:
			t.Fatalf("no login prompt after Enter: %q", seen.String())
		}
	}
	s.Close()

	killed, err := next.Stop(ctx, "adopt1", false)
	if err != nil || killed {
		t.Fatalf("Stop = %v, %v: an adopted Debian guest must honour ACPI powerdown", killed, err)
	}
	waitEvent(t, events, "stopped")
	// The first manager, in this same process, is still QEMU's parent: the pid of the exited process
	// stays until it has reaped it, which can be a moment after the second one reports the stop.
	waitFor(t, "QEMU's pid to be gone", func() bool { return syscall.Kill(before.PID, 0) != nil })
}

// TestRealBootIsInTheLogAfterTheGuestStops: what a real kernel printed is readable with Logs once it has stopped.
func TestRealBootIsInTheLogAfterTheGuestStops(t *testing.T) {
	m, storage := realManager(t)
	goldenWithKernel(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"), needEnv(t, "BARYON_QEMU_IMG"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "log1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked, CPUs: 2, Memory: instance.GiB}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "log1"); err != nil {
		t.Fatal(err)
	}
	consoleUntil(t, m, "log1", "login:", 10*time.Minute)
	if _, err := m.Stop(ctx, "log1", true); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := m.Logs(ctx, "log1", LogsOptions{Tail: -1}, &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"instance started]", "Linux version", "login:"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the log lacks %q (%d bytes)", want, b.Len())
		}
	}
}

// TestRealStatsGrowWhileTheGuestBoots: the counters come from the real QEMU process and its block devices.
func TestRealStatsGrowWhileTheGuestBoots(t *testing.T) {
	m, storage := realManager(t)
	goldenWithKernel(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"), needEnv(t, "BARYON_QEMU_IMG"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "stat1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked, CPUs: 2, Memory: instance.GiB}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "stat1"); err != nil {
		t.Fatal(err)
	}
	read := func() Stat {
		all, err := m.Stats(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("%v, %v", all, err)
		}
		return all[0]
	}
	first := read()
	second := first
	grown := func() bool {
		return second.CPUNanos > first.CPUNanos && second.DiskRead > first.DiskRead && second.MemBytes >= 50<<20
	}
	// the disk is first read once the kernel and initrd are up, which takes a slow host longer
	for end := time.Now().Add(5 * time.Minute); !grown() && time.Now().Before(end); {
		time.Sleep(time.Second)
		second = read()
	}
	t.Logf("first %+v\nsecond %+v", first, second)
	if !grown() || second.MemLimit != 1<<30 {
		t.Errorf("a booting guest must be using CPU, reading its disk and holding memory: %+v -> %+v", first, second)
	}
	m.Stop(ctx, "stat1", true)
}
