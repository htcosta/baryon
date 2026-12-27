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

// same is the spec of what e.add stores, as a user would write it in a manifest.
func same(name string) instance.Spec {
	return instance.Spec{Name: name, Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB}
}

func update(t *testing.T, e *env, spec instance.Spec, dry bool) (*UpdateResult, error) {
	t.Helper()
	return e.m.Update(context.Background(), spec.Name, spec, dry)
}

func TestUpdateWithTheSameSpecChangesNothing(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	res, err := update(t, e, same("web1"), false)
	if err != nil || len(res.Changed) != 0 || res.RestartRequired {
		t.Fatalf("res = %+v, err %v", res, err)
	}
	select {
	case ev := <-events:
		t.Errorf("an unchanged update published %+v", ev)
	default:
	}
}

func TestUpdateStoresMutableChanges(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.CPUs, spec.Memory, spec.Autostart = 4, 2*instance.GiB, true
	spec.CloudInit = &instance.CloudInit{SSHKeys: []string{testKey}}
	res, err := update(t, e, spec, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Changed, ",") != "cpus,memory,autostart,cloud_init" || res.RestartRequired {
		t.Errorf("res = %+v (a stopped instance needs no restart)", res)
	}
	got, _ := e.m.Get("web1")
	if got.CPUs != 4 || got.Memory != 2*instance.GiB || !got.Autostart || got.CloudInit == nil || got.MAC != "52:54:00:00:00:01" {
		t.Errorf("stored = %+v", got.Instance)
	}
	// Doing it again is a no-op: apply must be idempotent.
	if res, err := update(t, e, spec, false); err != nil || len(res.Changed) != 0 {
		t.Errorf("second update = %+v, %v", res, err)
	}
}

func TestUpdateOfARunningInstanceSaysWhenARestartIsNeeded(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	spec := same("web1")
	spec.Autostart = true
	if res, err := update(t, e, spec, false); err != nil || res.RestartRequired {
		t.Errorf("autostart only: %+v, %v", res, err)
	}
	// By default a VM has no room for more CPUs: the change waits for the restart and says so.
	spec.CPUs = 2
	if res, err := update(t, e, spec, false); err != nil || !res.RestartRequired || len(res.Applied) != 0 || res.Info.State != StateRunning {
		t.Errorf("more cpus without max_cpus: %+v, %v", res, err)
	}
	spec.CPUs = 1
	// Fewer cannot be taken away from a running guest, nor can a field that is only read at boot.
	spec.CPUs = 1
	if res, err := update(t, e, spec, false); err != nil || !res.RestartRequired || len(res.Applied) != 0 {
		t.Errorf("fewer cpus: %+v, %v", res, err)
	}
	spec.Ports = []string{"18080:80"}
	if res, err := update(t, e, spec, false); err != nil || !res.RestartRequired {
		t.Errorf("ports: %+v, %v", res, err)
	}
}

func TestWhatWaitsForARestartIsShownAndForgottenWhenItStarts(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if info, _ := e.m.Get("web1"); len(info.Pending) != 0 {
		t.Errorf("a stopped instance has nothing pending: %v", info.Pending)
	}
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	spec := same("web1")
	spec.CPUs = 2
	update(t, e, spec, false)
	spec.Ports = []string{"18080:80"}
	update(t, e, spec, false)
	spec.Autostart = true // read at the daemon's start, not a restart of the guest
	update(t, e, spec, false)
	info, err := e.m.Get("web1")
	if err != nil || strings.Join(info.Pending, ",") != "cpus,ports" {
		t.Errorf("pending = %v, %v (want cpus,ports)", info.Pending, err)
	}
	if st := readRunState(e.m.runtimeDir("web1")); strings.Join(st.Pending, ",") != "cpus,ports" {
		t.Errorf("run state = %+v: a daemon that takes the guest over must know too", st)
	}
	if _, err := e.m.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if info, _ := e.m.Get("web1"); len(info.Pending) != 0 {
		t.Errorf("a restart applies them: %v", info.Pending)
	}
}

func TestCPUsAreHotAddedWhereTheVMWasStartedWithRoomForThem(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.MaxCPUs = 4
	update(t, e, spec, false)
	e.m.Start(context.Background(), "web1")
	spec.CPUs = 3
	res, err := update(t, e, spec, false)
	if err != nil || res.RestartRequired || strings.Join(res.Applied, ",") != "cpus" {
		t.Fatalf("%+v, %v", res, err)
	}
	if n := strings.Count(e.fakeLogText(), "cmd: device_add"); n != 2 {
		t.Errorf("%d CPUs were added, want 2", n)
	}
	// Raising the ceiling is for the next start: the running QEMU keeps the one it started with.
	spec.CPUs, spec.MaxCPUs = 6, 8
	if res, err := update(t, e, spec, false); err != nil || !res.RestartRequired || len(res.Applied) != 0 {
		t.Errorf("beyond what it was started with: %+v, %v", res, err)
	}
}

func TestMoreMemoryIsHotAddedInWholeBlocksAndTheRestWaitsForARestart(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false) // 128 MiB
	e.m.Start(context.Background(), "web1")
	spec := same("web1")

	spec.Memory = 256 * instance.MiB // +128 MiB: one block
	res, err := update(t, e, spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "memory" || res.RestartRequired {
		t.Fatalf("grow by a block: %+v, %v", res, err)
	}
	if !strings.Contains(e.fakeLogText(), "cmd: object-add") || !strings.Contains(e.fakeLogText(), "cmd: device_add") {
		t.Errorf("no DIMM was added:\n%s", e.fakeLogText())
	}
	// A size that is not a whole number of blocks is refused rather than rounded behind the user's back.
	spec.Memory = 300 * instance.MiB
	if _, err := update(t, e, spec, false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "128 MiB") {
		t.Errorf("300 MiB: %v", err)
	}
	// Less memory needs a restart.
	spec.Memory = 128 * instance.MiB
	if res, err := update(t, e, spec, false); err != nil || !res.RestartRequired || len(res.Applied) != 0 {
		t.Errorf("less memory: %+v, %v", res, err)
	}
}

func TestAMicroVMOrAStoppedVMGetsItsChangesAtTheNextStart(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.CPUs, spec.Memory, spec.MaxCPUs = 2, 512*instance.MiB, 4
	if res, err := update(t, e, spec, false); err != nil || res.RestartRequired || len(res.Applied) != 0 {
		t.Fatalf("stopped: %+v, %v: nothing is running to change", res, err)
	}
	e.m.Start(context.Background(), "web1")
	log := e.fakeLogText()
	for _, want := range []string{"-smp cpus=2,maxcpus=", "-m size=512M,slots=8,maxmem="} {
		if !strings.Contains(log, want) {
			t.Errorf("a started VM has no room to grow: lacks %q", want)
		}
	}
}

func TestAGuestStartedWithoutRoomKeepsTheChangeForTheRestart(t *testing.T) {
	e := newEnv(t, "no-dimm-room")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	spec := same("web1")
	spec.Memory = 256 * instance.MiB
	res, err := update(t, e, spec, false)
	if err != nil || !res.RestartRequired || len(res.Applied) != 0 {
		t.Fatalf("%+v, %v: QEMU said there is no room, which is not a failure", res, err)
	}
}

func TestDryRunReportsWithoutSaving(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	events, cancel := e.m.Subscribe()
	defer cancel()
	spec := same("web1")
	spec.CPUs = 8
	res, err := update(t, e, spec, true)
	if err != nil || !res.DryRun || strings.Join(res.Changed, ",") != "cpus" || res.Info.CPUs != 8 {
		t.Fatalf("res = %+v, err %v", res, err)
	}
	if got, _ := e.m.Get("web1"); got.CPUs != 1 {
		t.Errorf("a dry run saved cpus = %d", got.CPUs)
	}
	select {
	case ev := <-events:
		t.Errorf("a dry run published %+v", ev)
	default:
	}
	// and it still refuses what the real thing would refuse
	spec.Image = "other"
	if _, err := update(t, e, spec, true); !errors.Is(err, ErrInvalid) {
		t.Errorf("dry run of a forbidden change: %v", err)
	}
}

func TestUpdateRefusesToChangeWhatWasDecidedAtCreation(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	for name, mutate := range map[string]func(*instance.Spec){
		"image": func(s *instance.Spec) { s.Image = "debian-12" },
		"kind":  func(s *instance.Spec) { s.Kind = instance.KindMicroVM; s.Kernel = "/k" },
		"iso":   func(s *instance.Spec) { s.Image = ""; s.ISO = "/i.iso" },
		"clone": func(s *instance.Spec) { s.Clone = instance.CloneLinked },
	} {
		spec := same("web1")
		mutate(&spec)
		_, err := update(t, e, spec, false)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "delete and recreate") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Create-time choices the manifest does not mention are left alone.
	if res, err := update(t, e, same("web1"), false); err != nil || len(res.Changed) != 0 {
		t.Errorf("unspecified clone/disk: %+v, %v", res, err)
	}
}

func TestUpdateValidates(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	bad := same("web1")
	bad.CPUs = 1000
	if _, err := update(t, e, bad, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("cpus: %v", err)
	}
	other := same("web2")
	if _, err := e.m.Update(context.Background(), "web1", other, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("name mismatch: %v", err)
	}
	if _, err := update(t, e, same("ghost"), false); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("missing instance: %v", err)
	}
	badCI := same("web1")
	badCI.CloudInit = &instance.CloudInit{SSHKeys: []string{"nope"}}
	if _, err := update(t, e, badCI, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("cloud_init: %v", err)
	}
	if got, _ := e.m.Get("web1"); got.CPUs != 1 || got.CloudInit != nil {
		t.Errorf("a refused update changed the instance: %+v", got.Instance)
	}
}

func TestUpdateMovesAStoppedInstanceToAnotherNetwork(t *testing.T) {
	e, nets := withNets(t, "")
	e.addOn(t, "web1", "lab")
	spec := same("web1")
	spec.Network = "default"
	res, err := update(t, e, spec, false)
	if err != nil || strings.Join(res.Changed, ",") != "network" {
		t.Fatalf("res = %+v, err %v", res, err)
	}
	if got := strings.Join(nets.log(), ";"); got != "release lab web1" {
		t.Errorf("calls = %s (the old address must be given back)", got)
	}
	if got, _ := e.m.Get("web1"); got.Network != "default" {
		t.Errorf("network = %q", got.Network)
	}

	spec.Network = "nope"
	if _, err := update(t, e, spec, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown network: %v", err)
	}
	spec.Network = "" // not mentioned: keep
	if res, err := update(t, e, spec, false); err != nil || len(res.Changed) != 0 {
		t.Errorf("empty network: %+v, %v", res, err)
	}
}

func TestUpdateRefusesANetworkChangeWhileRunning(t *testing.T) {
	e, _ := withNets(t, "")
	e.addOn(t, "web1", "user")
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	spec := same("web1")
	spec.Network = "lab"
	if _, err := update(t, e, spec, false); !errors.Is(err, ErrRunning) {
		t.Errorf("err = %v", err)
	}
}

// withRealDisk gives the test instance a real qcow2 disk of the given size.
func withRealDisk(t *testing.T, e *env, name string, size int64) string {
	t.Helper()
	needQemuImg(t, e)
	dir, _ := e.m.store.Dir(name)
	p := filepath.Join(dir, "disk.qcow2")
	os.Remove(p)
	if err := e.m.cfg.QEMUImg.Create(context.Background(), p, size); err != nil {
		t.Fatal(err)
	}
	return p
}

func virtualSize(t *testing.T, e *env, path string) int64 {
	t.Helper()
	info, err := e.m.cfg.QEMUImg.Info(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return info.VirtualSize
}

func TestTheDiskOfAStoppedInstanceGrowsAndNeverShrinks(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	path := withRealDisk(t, e, "web1", 1<<30)
	spec := same("web1")
	spec.Disk = 2 * instance.GiB
	res, err := update(t, e, spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disk" || res.RestartRequired {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := virtualSize(t, e, path); got != 2<<30 {
		t.Errorf("virtual size = %d", got)
	}
	if got, _ := e.m.Get("web1"); got.Disk != 2*instance.GiB {
		t.Errorf("the record says %s", got.Disk)
	}
	// The same again is nothing to do; a smaller size is refused and leaves the disk alone.
	if res, err := update(t, e, spec, false); err != nil || len(res.Changed) != 0 {
		t.Errorf("repeat: %+v, %v", res, err)
	}
	spec.Disk = instance.GiB
	if _, err := update(t, e, spec, false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "bigger but not smaller") {
		t.Errorf("shrink: %v", err)
	}
	if got := virtualSize(t, e, path); got != 2<<30 {
		t.Errorf("a refused shrink changed the disk to %d", got)
	}
}

func TestTheDiskOfARunningInstanceGrowsThroughTheMonitor(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	path := withRealDisk(t, e, "web1", 1<<30)
	e.m.Start(context.Background(), "web1")
	spec := same("web1")
	spec.Disk = 3 * instance.GiB
	res, err := update(t, e, spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disk" || res.RestartRequired {
		t.Fatalf("%+v, %v", res, err)
	}
	if !strings.Contains(e.fakeLogText(), "cmd: block_resize") {
		t.Errorf("the running QEMU was not told:\n%s", e.fakeLogText())
	}
	// The file itself is the running QEMU's to resize: baryon must not touch it behind its back.
	if got := virtualSize(t, e, path); got != 1<<30 {
		t.Errorf("the file was resized under a running QEMU: %d", got)
	}
}

func TestADryRunOfAGrowthSaysWhatWouldBeApplied(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	path := withRealDisk(t, e, "web1", 1<<30)
	e.m.Start(context.Background(), "web1")
	spec := same("web1")
	spec.MaxCPUs = 4
	update(t, e, spec, false)
	e.m.Stop(context.Background(), "web1", true)
	e.m.Start(context.Background(), "web1") // restarted with room for CPUs
	spec.Disk, spec.CPUs = 2*instance.GiB, 2
	res, err := update(t, e, spec, true)
	if err != nil || len(res.Applied) != 2 || res.RestartRequired {
		t.Fatalf("%+v, %v", res, err)
	}
	if strings.Contains(e.fakeLogText(), "block_resize") || strings.Contains(e.fakeLogText(), "device_add") || virtualSize(t, e, path) != 1<<30 {
		t.Error("a dry run changed something")
	}
}

// The changes are made to the running guest one after the other. When a later one fails, the earlier ones are in effect, and
// the record has to say so: it used to be left as it was, showing fewer CPUs than the guest has.
func TestWhatWasAppliedBeforeAFailureIsRecorded(t *testing.T) {
	e := newEnv(t, "memory-breaks")
	e.add(t, "web1", false, false) // 128 MiB
	spec := same("web1")
	spec.MaxCPUs = 4
	update(t, e, spec, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	before, _ := e.m.store.Get("web1")
	spec.CPUs = 3
	spec.Memory = 256 * instance.MiB // the CPUs come first and work; the memory fails
	res, err := update(t, e, spec, false)
	if err == nil || res != nil || !strings.Contains(err.Error(), "memory backend") || !strings.Contains(err.Error(), "already applied") || !strings.Contains(err.Error(), "cpus") {
		t.Fatalf("res %+v, err %v: want the failure, and what had been applied", res, err)
	}
	after, err := e.m.store.Get("web1")
	if err != nil {
		t.Fatal(err)
	}
	if after.CPUs != 3 {
		t.Errorf("the record says %d CPUs, the guest has 3", after.CPUs)
	}
	if after.Memory != before.Memory {
		t.Errorf("the record says %s of memory: that change never happened", after.Memory)
	}
}

func TestADryRunThatFailsRecordsNothing(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	before, _ := e.m.store.Get("web1")
	spec := same("web1")
	spec.CPUs = before.CPUs + 1
	if _, err := update(t, e, spec, true); err != nil {
		t.Fatal(err)
	}
	after, _ := e.m.store.Get("web1")
	if after.CPUs != before.CPUs {
		t.Errorf("a dry run changed the record: %d CPUs", after.CPUs)
	}
}

func TestRecordOfWhatWasAppliedTakesOnlyTheAppliedFields(t *testing.T) {
	cur := &instance.Instance{Spec: instance.Spec{CPUs: 1, Memory: 128 * instance.MiB, Disk: 10 * instance.GiB}}
	next := &instance.Instance{Spec: instance.Spec{CPUs: 4, Memory: 512 * instance.MiB, Disk: 20 * instance.GiB, NICs: []instance.NIC{{Network: "lab"}}}}
	got := recordOfWhatWasApplied(cur, next, []string{"cpus", "disk"})
	if got.CPUs != 4 || got.Disk != 20*instance.GiB || got.Memory != 128*instance.MiB || len(got.NICs) != 0 {
		t.Errorf("record = %+v", got.Spec)
	}
	if cur.CPUs != 1 {
		t.Error("the current record was modified")
	}
}
