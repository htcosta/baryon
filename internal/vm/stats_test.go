package vm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadProcParsesCPUAndResidentMemory(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "42"), 0o755)
	// utime 300 and stime 200 ticks are 5 s of CPU; rss 1000 pages; the name holds a space and a parenthesis.
	stat := "42 (qemu (x) y) S 1 42 42 0 -1 4194560 100 0 0 0 300 200 0 0 20 0 5 0 1000 1000000 1000 18446744073709551615"
	os.WriteFile(filepath.Join(root, "42", "stat"), []byte(stat), 0o644)
	cpu, rss, err := readProc(root, 42)
	if err != nil || cpu != 5_000_000_000 || rss != 1000*uint64(os.Getpagesize()) {
		t.Fatalf("cpu %d rss %d err %v", cpu, rss, err)
	}
	if _, _, err := readProc(root, 43); err == nil {
		t.Error("a missing process")
	}
	os.MkdirAll(filepath.Join(root, "44"), 0o755)
	os.WriteFile(filepath.Join(root, "44", "stat"), []byte("44 (x) S 1"), 0o644)
	if _, _, err := readProc(root, 44); err == nil {
		t.Error("a truncated stat")
	}
}

func TestStatsOfARunningAndAStoppedInstance(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "up1", false, false)
	e.add(t, "down1", false, false)
	if err := e.m.Start(context.Background(), "up1"); err != nil {
		t.Fatal(err)
	}
	stats, err := e.m.Stats(context.Background())
	if err != nil || len(stats) != 2 {
		t.Fatalf("%+v, %v", stats, err)
	}
	by := map[string]Stat{}
	for _, s := range stats {
		by[s.Name] = s
	}
	up, down := by["up1"], by["down1"]
	if up.State != StateRunning || up.MemBytes == 0 || up.MemLimit != 128<<20 || up.CPUs != 1 {
		t.Errorf("running: %+v", up)
	}
	if up.DiskRead != 4097 || up.DiskWrite != 8192 {
		t.Errorf("disk counters are summed over the devices QEMU reports: %+v", up)
	}
	if up.NetKnown {
		t.Error("the user network has no counters the host can read")
	}
	if down.State != StateStopped || down.MemBytes != 0 || down.CPUNanos != 0 || down.MemLimit != 128<<20 {
		t.Errorf("stopped: %+v: only its state and configuration", down)
	}
	if strings.Contains(up.Name+down.Name, "container") {
		t.Error("containers are the other manager's")
	}
}
