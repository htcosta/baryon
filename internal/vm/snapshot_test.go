package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/instance"
)

func tagsOf(t *testing.T, e *env, file string) []string {
	t.Helper()
	tags, err := e.m.cfg.QEMUImg.SnapshotTags(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	return tags
}

func TestAStoppedInstanceIsSnapshottedOnAllItsDisksAndRestoredAndDeleted(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	system := withRealDisk(t, e, "web1", 1<<30)
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "data", Size: instance.GiB}}
	update(t, e, spec, false)
	ctx := context.Background()

	rec, err := e.m.SnapshotCreate(ctx, "web1", "before-upgrade", "first")
	if err != nil || rec.Memory || strings.Join(rec.Disks, ",") != "disk0,data" || rec.Comment != "first" {
		t.Fatalf("%+v, %v", rec, err)
	}
	dir, _ := e.m.store.Dir("web1")
	data := filepath.Join(dir, "disks", "data.qcow2")
	for _, f := range []string{system, data} {
		if tags := tagsOf(t, e, f); len(tags) != 1 || tags[0] != "before-upgrade" {
			t.Errorf("%s has snapshots %v", f, tags)
		}
	}
	if _, err := e.m.SnapshotCreate(ctx, "web1", "before-upgrade", ""); !errors.Is(err, instance.ErrExists) {
		t.Errorf("the same name twice: %v", err)
	}
	if _, err := e.m.SnapshotCreate(ctx, "web1", "Bad Name", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bad name: %v", err)
	}
	list, _ := e.m.Snapshots("web1")
	if len(list) != 1 || list[0].Name != "before-upgrade" || list[0].Created.IsZero() {
		t.Errorf("list = %+v", list)
	}
	if err := e.m.SnapshotRestore(ctx, "web1", "before-upgrade", false); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := e.m.SnapshotRestore(ctx, "web1", "nope", false); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("an unknown snapshot: %v", err)
	}
	if err := e.m.SnapshotDelete(ctx, "web1", "before-upgrade"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{system, data} {
		if tags := tagsOf(t, e, f); len(tags) != 0 {
			t.Errorf("%s still has %v", f, tags)
		}
	}
	if list, _ := e.m.Snapshots("web1"); len(list) != 0 {
		t.Errorf("the record still has %+v", list)
	}
}

func TestARunningGuestIsSnapshottedWithItsMemoryAndRestoredInPlace(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	withRealDisk(t, e, "web1", 1<<30)
	e.m.Start(context.Background(), "web1")
	ctx := context.Background()
	rec, err := e.m.SnapshotCreate(ctx, "web1", "live1", "")
	if err != nil || !rec.Memory {
		t.Fatalf("%+v, %v", rec, err)
	}
	log := e.fakeLogText()
	if !strings.Contains(log, "cmd: snapshot-save") || !strings.Contains(log, "cmd: query-jobs") || !strings.Contains(log, "cmd: job-dismiss") {
		t.Errorf("the job was not run and dismissed:\n%s", log)
	}
	if err := e.m.SnapshotRestore(ctx, "web1", "live1", false); err != nil {
		t.Fatal(err)
	}
	log = e.fakeLogText()
	if !strings.Contains(log, "cmd: snapshot-load") || !strings.Contains(log, "cmd: cont") {
		t.Errorf("not loaded and resumed:\n%s", log)
	}
	// Disks only needs the guest stopped.
	if err := e.m.SnapshotRestore(ctx, "web1", "live1", true); !errors.Is(err, ErrRunning) {
		t.Errorf("disk-only restore of a running guest: %v", err)
	}
	if err := e.m.SnapshotDelete(ctx, "web1", "live1"); err != nil || !strings.Contains(e.fakeLogText(), "cmd: snapshot-delete") {
		t.Errorf("delete: %v", err)
	}
}

func TestAStoppedInstanceIsRestoredWithItsMemoryByStartingItPaused(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	withRealDisk(t, e, "web1", 1<<30)
	ctx := context.Background()
	e.m.Start(ctx, "web1")
	e.m.SnapshotCreate(ctx, "web1", "live1", "")
	e.m.Stop(ctx, "web1", false)
	if err := e.m.SnapshotRestore(ctx, "web1", "live1", false); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	if !strings.Contains(log, " -S ") {
		t.Errorf("QEMU was not started paused:\n%s", log)
	}
	if !strings.Contains(log, "cmd: snapshot-load") || !strings.Contains(log, "cmd: cont") || e.state(t, "web1") != StateRunning {
		t.Errorf("not loaded and running (%s):\n%s", e.state(t, "web1"), log)
	}
}

func TestAFailedLoadLeavesNothingRunning(t *testing.T) {
	e := newEnv(t, "snapshot-fails")
	e.add(t, "web1", false, false)
	withRealDisk(t, e, "web1", 1<<30)
	ctx := context.Background()
	// The fake fails every snapshot job, so write the record by hand to have something to restore.
	dir, _ := e.m.store.Dir("web1")
	e.m.writeSnapshots(dir, []Snapshot{{Name: "live1", Memory: true, Disks: []string{"disk0"}}})
	err := e.m.SnapshotRestore(ctx, "web1", "live1", false)
	if err == nil || !strings.Contains(err.Error(), "does not support snapshots") {
		t.Fatalf("err = %v: QEMU's own reason should reach the user", err)
	}
	if e.state(t, "web1") != StateStopped {
		t.Error("a guest that could not be restored was left running")
	}
	if _, err := e.m.SnapshotCreate(ctx, "web1", "again", ""); err != nil {
		t.Fatalf("a stopped instance is snapshotted by its disks, whatever QEMU would say: %v", err)
	}
}

func TestSnapshotsRefuseWhatCannotHoldThem(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	withRealDisk(t, e, "web1", 1<<30)
	raw := filepath.Join(t.TempDir(), "x.raw")
	if err := writeFile(raw, 1<<20); err != nil {
		t.Fatal(err)
	}
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "backup", Path: raw}}
	update(t, e, spec, false)
	if _, err := e.m.SnapshotCreate(context.Background(), "web1", "s1", ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "raw image or device") {
		t.Fatalf("err = %v", err)
	}
	// The snapshot of a memory-holding kind must be restored on the same hardware.
	dir, _ := e.m.store.Dir("web1")
	e.m.writeSnapshots(dir, []Snapshot{{Name: "old", Memory: true, Disks: []string{"disk0", "other"}}})
	spec.Disks = nil
	update(t, e, spec, false)
	if err := e.m.SnapshotRestore(context.Background(), "web1", "old", false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("err = %v", err)
	}
	if _, err := e.m.Snapshots("nope"); err == nil {
		t.Error("an unknown instance")
	}
}

func writeFile(p string, n int) error { return os.WriteFile(p, make([]byte, n), 0o644) }
