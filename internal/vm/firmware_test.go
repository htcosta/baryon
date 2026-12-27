package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

// withFirmware gives the Manager a UEFI pair: stand-in files, so only the plumbing is tested.
func withFirmware(t *testing.T, e *env) qemu.Firmware {
	t.Helper()
	dir := t.TempDir()
	fw := qemu.Firmware{Code: filepath.Join(dir, "CODE.fd"), Vars: filepath.Join(dir, "VARS.fd")}
	os.WriteFile(fw.Code, []byte("firmware code"), 0o644)
	os.WriteFile(fw.Vars, []byte("variable store template"), 0o644)
	e.m.cfg.Firmware = fw
	return fw
}

func TestFirmwareDefaultsToUEFIWhenTheHostHasItAndIsRecorded(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	ctx := context.Background()

	bios, err := e.m.Create(ctx, instance.Spec{Name: "b1", Image: "debian-13"})
	if err != nil || bios.Firmware != instance.FirmwareBIOS {
		t.Fatalf("a host without OVMF: %+v, %v", bios, err)
	}
	if _, err := os.Stat(filepath.Join(e.storage, "instances", "b1", "nvram.fd")); err == nil {
		t.Error("a BIOS VM got a variable store")
	}

	fw := withFirmware(t, e)
	u, err := e.m.Create(ctx, instance.Spec{Name: "u1", Image: "debian-13"})
	if err != nil || u.Firmware != instance.FirmwareUEFI {
		t.Fatalf("a host with OVMF: %+v, %v", u, err)
	}
	nv := filepath.Join(e.storage, "instances", "u1", "nvram.fd")
	if b, _ := os.ReadFile(nv); string(b) != "variable store template" {
		t.Errorf("nvram.fd = %q", b)
	}
	if fi, _ := os.Stat(nv); fi.Mode().Perm() != 0o600 {
		t.Errorf("nvram.fd is %v", fi.Mode())
	}
	if b, _ := os.ReadFile(fw.Vars); string(b) != "variable store template" {
		t.Error("the template was changed")
	}
	// An explicit choice wins, either way.
	if x, err := e.m.Create(ctx, instance.Spec{Name: "x1", Image: "debian-13", Firmware: instance.FirmwareBIOS}); err != nil || x.Firmware != instance.FirmwareBIOS {
		t.Errorf("explicit bios: %+v, %v", x, err)
	}
	// What was recorded stays: a later host without OVMF does not change how an installed VM boots.
	if got, _ := e.m.Get("b1"); got.Firmware != instance.FirmwareBIOS {
		t.Errorf("b1 = %q", got.Firmware)
	}
}

func TestUEFIWithoutFirmwareIsRefusedWithAWayOut(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	_, err := e.m.Create(context.Background(), instance.Spec{Name: "u1", Image: "debian-13", Firmware: instance.FirmwareUEFI})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "OVMF") || !strings.Contains(err.Error(), "qemu.firmware") {
		t.Fatalf("got %v", err)
	}
	if _, err := e.m.Get("u1"); err == nil {
		t.Error("a refused create left a record")
	}
}

func TestMicroVMsAndContainersGetNoFirmware(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	withFirmware(t, e)
	k := filepath.Join(t.TempDir(), "vmlinuz")
	os.WriteFile(k, []byte("k"), 0o644)
	m, err := e.m.Create(context.Background(), instance.Spec{Name: "m1", Kind: instance.KindMicroVM, Image: "debian-13", Kernel: k})
	if err != nil || m.Firmware != "" {
		t.Fatalf("microvm: %+v, %v", m, err)
	}
	if _, err := e.m.Create(context.Background(), instance.Spec{Name: "m2", Kind: instance.KindMicroVM, Image: "debian-13", Kernel: k, Firmware: "uefi"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("microvm with firmware: %v", err)
	}
}

func TestAUEFIVMStartsWithItsFirmwareAndItsOwnVariableStore(t *testing.T) {
	e := newEnv(t, "")
	fw := withFirmware(t, e)
	e.add(t, "web1", false, false)
	inst, _ := e.m.store.Get("web1")
	inst.Firmware = instance.FirmwareUEFI
	e.m.store.Save(inst)
	dir, _ := e.m.store.Dir("web1")
	os.WriteFile(filepath.Join(dir, "nvram.fd"), []byte("mine"), 0o600)

	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	for _, want := range []string{
		"-drive if=pflash,unit=0,format=raw,readonly=on,file=" + fw.Code,
		"-drive if=pflash,unit=1,format=raw,file=" + filepath.Join(dir, "nvram.fd"),
		"-device virtio-blk-pci,drive=disk0,bootindex=1",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("qemu arguments lack %q:\n%s", want, log)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "nvram.fd")); string(b) != "mine" {
		t.Errorf("a start replaced the variable store: %q", b)
	}
}

func TestAVMStoredBeforeFirmwareExistedStillBootsWithBIOS(t *testing.T) {
	e := newEnv(t, "")
	withFirmware(t, e)
	e.add(t, "old1", false, false) // Firmware is empty: how it was installed
	e.m.Start(context.Background(), "old1")
	if strings.Contains(e.fakeLogText(), "pflash") {
		t.Errorf("an old VM was switched to UEFI:\n%s", e.fakeLogText())
	}
}

func TestAMissingVariableStoreIsMadeAgainAndMissingFirmwareIsExplained(t *testing.T) {
	e := newEnv(t, "")
	fw := withFirmware(t, e)
	e.add(t, "web1", false, false)
	inst, _ := e.m.store.Get("web1")
	inst.Firmware = instance.FirmwareUEFI
	e.m.store.Save(inst)
	dir, _ := e.m.store.Dir("web1")
	ctx := context.Background()

	if err := e.m.Start(ctx, "web1"); err != nil { // no nvram.fd yet
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "nvram.fd")); string(b) != "variable store template" {
		t.Errorf("not remade: %q", b)
	}
	e.m.Stop(ctx, "web1", true)

	os.Remove(fw.Code) // the host lost its OVMF
	err := e.m.Start(ctx, "web1")
	if err == nil || !strings.Contains(err.Error(), "UEFI") || !strings.Contains(err.Error(), "OVMF") {
		t.Fatalf("got %v", err)
	}
	if e.state(t, "web1") != StateStopped {
		t.Error("not stopped after a refused start")
	}
}

func TestFirmwareCannotBeChangedOnAnExistingVM(t *testing.T) {
	e := newEnv(t, "")
	withFirmware(t, e)
	e.add(t, "web1", false, false)
	inst, _ := e.m.store.Get("web1")
	inst.Firmware = instance.FirmwareUEFI
	e.m.store.Save(inst)
	spec := instance.Spec{Name: "web1", Kind: instance.KindVM, Image: "x", Clone: instance.CloneFull, CPUs: 1, Memory: 128 * instance.MiB}
	if _, err := e.m.Update(context.Background(), "web1", spec, false); err != nil {
		t.Errorf("a spec that leaves firmware out does not care: %v", err)
	}
	spec.Firmware = instance.FirmwareBIOS
	if _, err := e.m.Update(context.Background(), "web1", spec, false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "firmware") {
		t.Errorf("changing firmware: %v", err)
	}
	spec.Firmware = instance.FirmwareUEFI
	if _, err := e.m.Update(context.Background(), "web1", spec, false); err != nil {
		t.Errorf("restating it: %v", err)
	}
}
