//go:build integration

package vm

import (
	"context"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

const tickLoop = "#cloud-config\nruncmd:\n  - [ sh, -c, \"(i=0; while :; do echo BARYONTICK $i end; i=$((i+1)); sleep 2; done) > /dev/console 2>&1 &\" ]\n"

var tickRe = regexp.MustCompile(`BARYONTICK (\d+) end`)

// ticks reads the console until what the guest has printed satisfies done, and returns the numbers it printed, in order.
func ticks(t *testing.T, m *Manager, name string, d time.Duration, done func(seen []int) bool) []int {
	t.Helper()
	s, err := m.Console(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var buf []byte
	var seen []int
	deadline := time.After(d)
	for {
		select {
		case b, ok := <-s.Out():
			if !ok {
				t.Fatalf("console ended: %v", s.Err())
			}
			buf = append(buf, b...)
			seen = seen[:0]
			for _, mt := range tickRe.FindAllSubmatch(buf, -1) {
				n, _ := strconv.Atoi(string(mt[1]))
				seen = append(seen, n)
			}
			if done(seen) {
				return seen
			}
		case <-deadline:
			t.Fatalf("timed out; ticks seen: %v", seen)
		}
	}
}

// TestRealSnapshotBringsTheGuestBackWhereItWas takes a snapshot of a running Debian guest while it counts, lets it count
// on, and restores it: the counter must go back, which only a restored memory can do. Then the same from a stopped VM.
func TestRealSnapshotBringsTheGuestBackWhereItWas(t *testing.T) {
	m, storage := realManager(t)
	if os.Getenv("BARYON_TEST_FIRMWARE") != "uefi" { // BIOS by default: the snapshot is not about firmware
		t.Log("BIOS")
	} else {
		fw, ok := qemu.FindFirmware(qemu.DataDirs(m.cfg.QEMUArgs)...)
		if !ok {
			t.Skip("no OVMF found")
		}
		m.cfg.Firmware = fw
	}
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "snap1", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 1, Memory: 1 * instance.GiB,
		CloudInit: &instance.CloudInit{UserData: tickLoop}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "snap1"); err != nil {
		t.Fatal(err)
	}
	ticks(t, m, "snap1", 14*time.Minute, func(s []int) bool { return len(s) > 0 && s[len(s)-1] >= 2 })
	if _, err := m.SnapshotCreate(ctx, "snap1", "s1", "while counting"); err != nil {
		t.Fatal(err)
	}
	// What the guest says right after the snapshot is where it was; let it run well past that.
	seen := ticks(t, m, "snap1", 5*time.Minute, func(s []int) bool { return len(s) > 0 && s[len(s)-1] >= 14 })
	atSnapshot := seen[0]
	t.Logf("snapshot taken at about tick %d; the guest has since counted to %d", atSnapshot, seen[len(seen)-1])

	if err := m.SnapshotRestore(ctx, "snap1", "s1", false); err != nil {
		t.Fatal(err)
	}
	after := ticks(t, m, "snap1", 3*time.Minute, func(s []int) bool { return len(s) >= 2 })
	t.Logf("after the restore the guest counts %v", after)
	if after[0] > atSnapshot+4 || after[0] < atSnapshot-2 {
		t.Errorf("after the restore the counter is at %d, not near %d where the snapshot was taken", after[0], atSnapshot)
	}

	// From a stopped VM: started paused, loaded, resumed.
	if _, err := m.Stop(ctx, "snap1", true); err != nil {
		t.Fatal(err)
	}
	if err := m.SnapshotRestore(ctx, "snap1", "s1", false); err != nil {
		t.Fatal(err)
	}
	again := ticks(t, m, "snap1", 3*time.Minute, func(s []int) bool { return len(s) >= 2 })
	t.Logf("restored from stopped, the guest counts %v", again)
	if again[0] > atSnapshot+4 {
		t.Errorf("restored from a stopped VM the counter is at %d: a fresh boot would start near 0 and a restore near %d", again[0], atSnapshot)
	}
	if err := m.SnapshotDelete(ctx, "snap1", "s1"); err != nil {
		t.Fatal(err)
	}
	m.Stop(ctx, "snap1", true)
}
