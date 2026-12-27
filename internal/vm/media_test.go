package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

func isoFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tools.iso")
	if err := os.WriteFile(p, []byte("iso"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEveryVMStartsWithAnEmptyDriveThatCanTakeMediaLater(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if want := "-drive id=cd0,if=none,media=cdrom,readonly=on -device ide-cd,id=cdrom0,drive=cd0"; !strings.Contains(e.fakeLogText(), want) {
		t.Errorf("no empty drive:\n%s", e.fakeLogText())
	}
	if strings.Contains(e.fakeLogText(), "-boot") {
		t.Errorf("an empty drive changed the boot order:\n%s", e.fakeLogText())
	}
}

func TestAttachToAStoppedVMGoesIntoEveryLaterStartWithoutBootingFromIt(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	iso := isoFile(t)
	ctx := context.Background()
	info, err := e.m.AttachISO(ctx, "web1", iso)
	if err != nil || info.Media != iso {
		t.Fatalf("got %+v, %v", info, err)
	}
	e.m.Start(ctx, "web1")
	if !strings.Contains(e.fakeLogText(), "readonly=on,file="+iso) {
		t.Errorf("the ISO is not in the drive:\n%s", e.fakeLogText())
	}
	if strings.Contains(e.fakeLogText(), "once=d") {
		t.Errorf("a plain ISO is not booted from:\n%s", e.fakeLogText())
	}
	e.m.Stop(ctx, "web1", false)
	if _, err := e.EjectISO(t, "web1"); err != nil {
		t.Fatal(err)
	}
	e.m.Start(ctx, "web1")
	if strings.Count(e.fakeLogText(), "file="+iso) != 1 { // once, from the first start
		t.Errorf("the ejected ISO came back:\n%s", e.fakeLogText())
	}
}

func (e *env) EjectISO(t *testing.T, name string) (*Info, error) {
	t.Helper()
	return e.m.EjectISO(context.Background(), name)
}

func TestAttachAndEjectOnARunningVMUseTheMonitor(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	iso := isoFile(t)
	ctx := context.Background()
	e.m.Start(ctx, "web1")
	events, cancel := e.m.Subscribe()
	defer cancel()

	if _, err := e.m.AttachISO(ctx, "web1", iso); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	if !strings.Contains(log, "cmd: blockdev-open-tray") || !strings.Contains(log, "cmd: blockdev-change-medium") || !strings.Contains(log, "medium: "+iso) {
		t.Errorf("monitor commands:\n%s", log)
	}
	if ev := waitEvent(t, events, "iso-attached"); ev.Detail != iso {
		t.Errorf("event = %+v", ev)
	}
	if i, _ := e.m.Get("web1"); i.Media != iso {
		t.Errorf("not recorded: %+v", i.Instance)
	}

	if _, err := e.m.EjectISO(ctx, "web1"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, "iso-ejected")
	if i, _ := e.m.Get("web1"); i.Media != "" {
		t.Errorf("still recorded: %+v", i.Instance)
	}
	if _, err := e.m.EjectISO(ctx, "web1"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no ISO attached") {
		t.Errorf("ejecting nothing: %v", err)
	}
}

func TestAttachToAnAlreadyEmptyDriveIsFine(t *testing.T) {
	e := newEnv(t, "empty-drive") // removing a medium that is not there is reported by QEMU, not an error here
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	if _, err := e.m.AttachISO(context.Background(), "web1", isoFile(t)); err != nil {
		t.Fatal(err)
	}
}

func TestAttachReplacesTheInstallISOAndAResetDoesNotEjectTheNewOne(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "inst1", true, false) // an install ISO is attached
	iso := isoFile(t)
	ctx := context.Background()
	e.m.Start(ctx, "inst1")
	if _, err := e.m.AttachISO(ctx, "inst1", iso); err != nil {
		t.Fatal(err)
	}
	i, _ := e.m.Get("inst1")
	if i.ISOAttached || i.Media != iso {
		t.Fatalf("record: %+v", i.Instance)
	}
	opens := strings.Count(e.fakeLogText(), "cmd: blockdev-open-tray")
	mon := e.m.running["inst1"].mon.Load()
	if err := mon.Execute(ctx, "system_reset", nil, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // the RESET event is handled in the background
	if got := strings.Count(e.fakeLogText(), "cmd: blockdev-open-tray"); got != opens {
		t.Errorf("a reset ejected the attached ISO (%d tray openings, %d before)", got, opens)
	}
}

func TestMediaRefusals(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.store.Create(&instance.Instance{Spec: instance.Spec{Name: "m1", Kind: instance.KindMicroVM, Image: "x", Kernel: "/k", CPUs: 1, Memory: 128 * instance.MiB}})
	e.m.store.Create(&instance.Instance{Spec: instance.Spec{Name: "c1", Kind: instance.KindContainer, Image: "alpine:3"}})
	ctx := context.Background()
	iso := isoFile(t)
	for name, tc := range map[string]struct {
		inst, path string
		want       error
		text       string
	}{
		"unknown":         {"nope", iso, instance.ErrNotFound, ""},
		"microvm":         {"m1", iso, ErrInvalid, "no CD-ROM drive"},
		"container":       {"c1", iso, ErrInvalid, "no CD-ROM drive"},
		"relative":        {"web1", "tools.iso", ErrInvalid, "must be absolute"},
		"missing":         {"web1", filepath.Join(t.TempDir(), "none.iso"), ErrInvalid, "not a readable file"},
		"a directory":     {"web1", t.TempDir(), ErrInvalid, "not a readable file"},
		"newline in path": {"web1", "/a\n-b", ErrInvalid, "must be absolute"},
	} {
		if _, err := e.m.AttachISO(ctx, tc.inst, tc.path); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := e.m.EjectISO(ctx, "m1"); !errors.Is(err, ErrInvalid) {
		t.Errorf("eject on a microVM: %v", err)
	}
}

func TestAnEjectThatTheMonitorRefusesLeavesTheRecordAlone(t *testing.T) {
	e := newEnv(t, "eject-fails")
	e.add(t, "web1", false, false)
	iso := isoFile(t)
	ctx := context.Background()
	e.m.AttachISO(ctx, "web1", iso) // stopped: just recorded
	e.m.Start(ctx, "web1")
	if _, err := e.m.EjectISO(ctx, "web1"); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("got %v", err)
	}
	if i, _ := e.m.Get("web1"); i.Media != iso {
		t.Errorf("the record says the ISO is gone although it is still in: %+v", i.Instance)
	}
}
