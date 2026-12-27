package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/instance"
)

func realQemuImg(t *testing.T, e *env) { t.Helper(); needQemuImg(t, e) }

func TestExtraDisksAreMadeAndPluggedInAtBoot(t *testing.T) {
	e := newEnv(t, "")
	realQemuImg(t, e)
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "data", Size: 2 * instance.GiB}}
	if res, err := update(t, e, spec, false); err != nil || len(res.Applied) != 0 || res.RestartRequired {
		t.Fatalf("stopped: %+v, %v", res, err)
	}
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	dir, _ := e.m.store.Dir("web1")
	file := filepath.Join(dir, "disks", "data.qcow2")
	if got := virtualSize(t, e, file); got != 2<<30 {
		t.Errorf("the disk file is %d bytes", got)
	}
	log := e.fakeLogText()
	for _, want := range []string{"id=drv-data,node-name=n-data,if=none,format=qcow2", "file=" + file, "virtio-blk-pci,id=dsk-data,drive=drv-data,serial=data"} {
		if !strings.Contains(log, want) {
			t.Errorf("QEMU was not given %q:\n%s", want, log)
		}
	}
	if !strings.Contains(log, "pcie-root-port,id=hp0") {
		t.Error("no root port is left free for hot-plugging")
	}
}

func TestADiskByPathIsAttachedAsItIsAndNeverMadeOrRemoved(t *testing.T) {
	e := newEnv(t, "")
	realQemuImg(t, e)
	e.add(t, "web1", false, false)
	src := filepath.Join(t.TempDir(), "backup.raw")
	os.WriteFile(src, make([]byte, 1<<20), 0o644)
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "backup", Path: src, ReadOnly: true}}
	update(t, e, spec, false)
	e.m.Start(context.Background(), "web1")
	if log := e.fakeLogText(); !strings.Contains(log, "format=raw,readonly=on,discard=unmap,file="+src) {
		t.Errorf("a raw, read-only disk:\n%s", log)
	}
	dir, _ := e.m.store.Dir("web1")
	if _, err := os.Stat(filepath.Join(dir, "disks")); err == nil {
		t.Error("a directory for disks baryon made was created for a disk it did not")
	}
}

func TestADiskIsHotPluggedIntoARunningGuestAndOutAgain(t *testing.T) {
	e := newEnv(t, "")
	realQemuImg(t, e)
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "data", Size: instance.GiB}}
	res, err := update(t, e, spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disks" || res.RestartRequired {
		t.Fatalf("add: %+v, %v", res, err)
	}
	log := e.fakeLogText()
	for _, want := range []string{"cmd: blockdev-add", "cmd: device_add"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %s:\n%s", want, log)
		}
	}
	dir, _ := e.m.store.Dir("web1")
	file := filepath.Join(dir, "disks", "data.qcow2")
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the disk file was not made: %v", err)
	}

	// Growing it goes through the monitor too.
	spec.Disks = []instance.Disk{{Name: "data", Size: 2 * instance.GiB}}
	if res, err := update(t, e, spec, false); err != nil || strings.Join(res.Applied, ",") != "disks" || strings.Count(e.fakeLogText(), "cmd: block_resize") != 1 {
		t.Fatalf("grow: %+v, %v", res, err)
	}

	// Taking it away asks the guest to release it, waits, and keeps the data.
	spec.Disks = nil
	res, err = update(t, e, spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disks" || res.RestartRequired {
		t.Fatalf("remove: %+v, %v", res, err)
	}
	log = e.fakeLogText()
	for _, want := range []string{"cmd: device_del", "cmd: qom-list", "cmd: blockdev-del"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %s:\n%s", want, log)
		}
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("detaching a disk deleted its data")
	}
	// Putting it back finds the same file: nothing is made anew.
	before, _ := os.Stat(file)
	spec.Disks = []instance.Disk{{Name: "data", Size: 2 * instance.GiB}}
	if _, err := update(t, e, spec, false); err != nil {
		t.Fatal(err)
	}
	// (the fake QEMU did not resize the file when told to, so it is grown to the size now asked for: the same file)
	if after, _ := os.Stat(file); !os.SameFile(before, after) {
		t.Error("the disk was recreated, losing its data")
	}
}

func TestAGuestThatWillNotLetGoOfADiskIsToldSoAndNothingIsSaved(t *testing.T) {
	e := newEnv(t, "stuck-unplug")
	realQemuImg(t, e)
	unplugWait = 300 * time.Millisecond
	t.Cleanup(func() { unplugWait = 30 * time.Second })
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "data", Size: instance.GiB}}
	update(t, e, spec, false)
	e.m.Start(context.Background(), "web1")
	// (the fake adds the device at boot only through the spec; plug it for the removal to have something to wait for)
	e.m.running["web1"].mon.Load().Execute(context.Background(), "device_add", map[string]any{"driver": "virtio-blk-pci", "id": "dsk-data"}, nil)
	spec.Disks = nil
	_, err := update(t, e, spec, false)
	if err == nil || !strings.Contains(err.Error(), "has not released") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := e.m.Get("web1"); len(got.Disks) != 1 {
		t.Errorf("the record lost the disk although the guest still has it: %+v", got.Disks)
	}
}

func TestNoFreeHotplugSlotLeavesTheDiskForTheRestart(t *testing.T) {
	e := newEnv(t, "hotplug-full")
	realQemuImg(t, e)
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	spec := same("web1")
	spec.Disks = []instance.Disk{{Name: "data", Size: instance.GiB}}
	_, err := update(t, e, spec, false)
	if err == nil || !strings.Contains(err.Error(), "no free hot-plug slot") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := e.m.Get("web1"); len(got.Disks) != 0 {
		t.Error("the spec was saved although the disk could not be plugged in")
	}
	if !strings.Contains(e.fakeLogText(), "cmd: blockdev-del") {
		t.Error("the block node of the failed disk was left in QEMU")
	}
}

func TestAMicroVMTakesExtraDisksAtTheNextStartOnly(t *testing.T) {
	e := newEnv(t, "")
	realQemuImg(t, e)
	e.add(t, "web1", false, false)
	inst, _ := e.m.store.Get("web1")
	inst.Kind, inst.Kernel = instance.KindMicroVM, "/k"
	e.m.store.Save(inst)
	k := filepath.Join(t.TempDir(), "k")
	os.WriteFile(k, []byte("k"), 0o644)
	inst.Kernel = k
	e.m.store.Save(inst)
	e.m.Start(context.Background(), "web1")
	spec := inst.Spec
	spec.Disks = []instance.Disk{{Name: "data", Size: instance.GiB}}
	res, err := update(t, e, spec, false)
	if err != nil || !res.RestartRequired || len(res.Applied) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestExtraInterfacesJoinTheirNetworksAndLeaveThem(t *testing.T) {
	e := newEnv(t, "")
	e.m.cfg.Networks = loopbackNetworks(t, config.ModeNAT)
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	spec := same("web1")
	spec.NICs = []instance.NIC{{Network: "lab"}}
	res, err := update(t, e, spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "nics" || res.RestartRequired {
		t.Fatalf("add: %+v, %v", res, err)
	}
	got, _ := e.m.Get("web1")
	if len(got.NICs) != 1 || got.NICs[0].MAC == "" {
		t.Fatalf("the interface has no MAC of its own: %+v", got.NICs)
	}
	mac := got.NICs[0].MAC
	if _, ok := e.m.cfg.Networks.Addr("lab", "web1"); !ok {
		t.Error("the interface has no address on its network")
	}
	log := e.fakeLogText()
	for _, want := range []string{"cmd: netdev_add", "cmd: device_add"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %s", want)
		}
	}
	// Re-applying the same list changes nothing and keeps the MAC.
	if res, err := update(t, e, spec, false); err != nil || len(res.Changed) != 0 {
		t.Errorf("again: %+v, %v", res, err)
	}
	if again, _ := e.m.Get("web1"); again.NICs[0].MAC != mac {
		t.Error("the MAC changed")
	}
	spec.NICs = nil
	if res, err := update(t, e, spec, false); err != nil || strings.Join(res.Applied, ",") != "nics" {
		t.Fatalf("remove: %+v, %v", res, err)
	}
	if !strings.Contains(e.fakeLogText(), "cmd: netdev_del") {
		t.Error("the backend was left in QEMU")
	}
	if _, ok := e.m.cfg.Networks.Addr("lab", "web1"); ok {
		t.Error("the address of a removed interface is still reserved")
	}
}

func TestExtraInterfacesAreCreatedWithTheInstanceAndTheirTapsGoWhenItStops(t *testing.T) {
	e := newEnv(t, "")
	realQemuImg(t, e)
	e.m.cfg.Networks = loopbackNetworks(t, config.ModeNAT)
	seedImage(t, e, "debian-13")
	inst, err := e.m.Create(context.Background(), instance.Spec{Name: "web1", Image: "debian-13", Network: "user", NICs: []instance.NIC{{Network: "lab"}}})
	if err != nil || inst.NICs[0].MAC == "" {
		t.Fatalf("%+v, %v", inst, err)
	}
	if _, err := e.m.Create(context.Background(), instance.Spec{Name: "web2", Image: "debian-13", NICs: []instance.NIC{{Network: "nowhere"}}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an interface on an unknown network: %v", err)
	}
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	if !strings.Contains(log, "id=nic-lab,ifname=") || !strings.Contains(log, "mac="+inst.NICs[0].MAC) {
		t.Errorf("the second interface is not on QEMU's command line:\n%s", log)
	}
	e.m.Stop(context.Background(), "web1", false)
	e.m.Delete("web1")
	if _, ok := e.m.cfg.Networks.Addr("lab", "web1"); ok {
		t.Error("deleting the instance left its address on the extra network")
	}
}

var _ = disk.QemuImg{}

// imgDouble is a qemu-img that records its arguments and prints the given JSON.
func imgDouble(t *testing.T, json string) (disk.QemuImg, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "args.log")
	bin := filepath.Join(dir, "qemu-img")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\ncat <<'EOF'\n"+json+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return disk.QemuImg{Bin: bin}, log
}

func hostDisk(t *testing.T, content []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

var qcow2Header = append([]byte("QFI\xfb"), make([]byte, 512)...)

// The guest can write an attached disk, so what it says about itself must not decide how the root daemon opens it.
func TestAttachedDiskFormatIsTheSpecsWord(t *testing.T) {
	e := newEnv(t, "ok")
	ctx := context.Background()

	img, _ := imgDouble(t, `{"format":"qcow2"}`)
	e.m.cfg.QEMUImg = img

	// not declared, looks like raw: raw, and qemu-img is not even asked
	if f, err := e.m.attachedFormat(ctx, instance.Disk{Name: "d", Path: hostDisk(t, make([]byte, 512))}); err != nil || f != "raw" {
		t.Errorf("an ordinary disk: format %q, err %v, want raw", f, err)
	}
	// not declared, but a forged or real qcow2 header: refused, with the fix named
	_, err := e.m.attachedFormat(ctx, instance.Disk{Name: "d", Path: hostDisk(t, qcow2Header)})
	if err == nil || !strings.Contains(err.Error(), "format: qcow2") || !strings.Contains(err.Error(), "format: raw") {
		t.Errorf("an undeclared qcow2 header must be refused with both ways out, got %v", err)
	}
	// declared raw: a forged header changes nothing, the guest gets bytes
	if f, err := e.m.attachedFormat(ctx, instance.Disk{Name: "d", Format: "raw", Path: hostDisk(t, qcow2Header)}); err != nil || f != "raw" {
		t.Errorf("declared raw: format %q, err %v, want raw", f, err)
	}
	// declared qcow2 and self-contained: qcow2
	if f, err := e.m.attachedFormat(ctx, instance.Disk{Name: "d", Format: "qcow2", Path: hostDisk(t, qcow2Header)}); err != nil || f != "qcow2" {
		t.Errorf("declared qcow2: format %q, err %v, want qcow2", f, err)
	}
}

func TestDeclaredQcow2MustBeSelfContainedAndIsReadAsQcow2(t *testing.T) {
	e := newEnv(t, "ok")
	ctx := context.Background()
	for name, json := range map[string]string{
		"backing file":       `{"format":"qcow2","full-backing-filename":"/etc/shadow","backing-filename":"/etc/shadow"}`,
		"external data file": `{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/var/lib/baryon/x"}}}`,
	} {
		img, log := imgDouble(t, json)
		e.m.cfg.QEMUImg = img
		_, err := e.m.attachedFormat(ctx, instance.Disk{Name: "d", Format: "qcow2", Path: hostDisk(t, qcow2Header)})
		if err == nil || !strings.Contains(err.Error(), "qemu-img convert") {
			t.Errorf("%s: want a refusal that says how to flatten, got %v", name, err)
		}
		if b, _ := os.ReadFile(log); !strings.Contains(string(b), "-f qcow2") {
			t.Errorf("%s: qemu-img must be told the format with -f, it was run as %q", name, b)
		}
	}
}

func TestDiskFormatIsValidated(t *testing.T) {
	s := same("v")
	s.Disks = []instance.Disk{{Name: "a", Path: "/dev/vg/a", Format: "vmdk"}, {Name: "b", Size: 1 << 30, Format: "raw"}}
	err := s.Validate()
	if err == nil || !strings.Contains(err.Error(), "raw or qcow2") || !strings.Contains(err.Error(), "only applies to a disk attached with a path") {
		t.Errorf("want both format errors, got %v", err)
	}
}
