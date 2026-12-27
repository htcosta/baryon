//go:build integration

package vm

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

// TestRealCloseShutsTheGuestDownBeforeTheDaemonExits is what a host shutdown asks of the daemon: with the guest
// booted, Close must have it power itself off (the guest's own shutdown messages are on its console), well inside
// the stop timeout, and leave it stopped.
func TestRealCloseShutsTheGuestDownBeforeTheDaemonExits(t *testing.T) {
	m, storage := realManager(t)
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	m.cfg.StopGrace = time.Minute // what daemon.stop_timeout allows at most
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{
		Name: "down1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked,
		CPUs: 2, Memory: 1 * instance.GiB, Kernel: needEnv(t, "BARYON_KERNEL"), Initrd: needEnv(t, "BARYON_INITRD"),
		Cmdline: "console=ttyS0 root=/dev/vda1 rootwait ro",
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "down1"); err != nil {
		t.Fatal(err)
	}
	consoleUntil(t, m, "down1", "login:", 12*time.Minute)

	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	m.Close(cctx)
	took := time.Since(start)

	if m.isRunning("down1") {
		t.Fatal("the guest is still running after Close")
	}
	var log bytes.Buffer
	if err := m.Logs(ctx, "down1", LogsOptions{Tail: -1}, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "Power down") && !strings.Contains(log.String(), "Reached target") {
		t.Errorf("no sign of the guest's own shutdown in its console log (it was killed?); tail: %s", tail(log.String()))
	}
	if took > 55*time.Second {
		t.Errorf("Close took %s: that is the kill, not a shutdown", took)
	}
	t.Logf("the guest shut itself down in %s", took.Round(time.Second))
}
