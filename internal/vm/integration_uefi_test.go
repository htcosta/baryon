//go:build integration

package vm

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

// TestRealUEFIBoot boots the Debian cloud image under QEMU's own OVMF through the Manager: the
// default for a VM when the host has OVMF. It checks that the guest really came up through UEFI (its
// kernel says so), and that the VM's own variable store was written, as a firmware does on a first
// boot. Same environment as TestRealCloudInit; OVMF is looked for in BARYON_QEMU_DATADIR.
func TestRealUEFIBoot(t *testing.T) {
	m, storage := realManager(t)
	fw, ok := qemu.FindFirmware(qemu.DataDirs(m.cfg.QEMUArgs)...)
	if !ok {
		t.Skip("no OVMF found (BARYON_QEMU_DATADIR should hold edk2-x86_64-code.fd and -vars.fd)")
	}
	m.cfg.Firmware = fw
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	ctx := context.Background()

	inst, err := m.Create(ctx, instance.Spec{Name: "uefi1", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 4, Memory: 1 * instance.GiB,
		CloudInit: &instance.CloudInit{}}) // no login is needed: the console shows the login prompt
	if err != nil {
		t.Fatal(err)
	}
	if inst.Firmware != instance.FirmwareUEFI {
		t.Fatalf("firmware = %q: UEFI should be the default when the host has OVMF", inst.Firmware)
	}
	nv := filepath.Join(storage, "instances", "uefi1", "nvram.fd")
	before, err := os.ReadFile(nv)
	if err != nil {
		t.Fatal(err)
	}
	template, _ := os.ReadFile(fw.Vars)
	if !bytes.Equal(before, template) {
		t.Fatal("the variable store is not a copy of the template")
	}

	if err := m.Start(ctx, "uefi1"); err != nil {
		t.Fatal(err)
	}
	out := consoleUntil(t, m, "uefi1", "login:", 14*time.Minute)
	if !strings.Contains(out, "EFI") && !strings.Contains(out, "EDK II") {
		t.Errorf("the guest booted but never mentioned EFI, so it may not have come through UEFI; tail: %s", tail(out))
	}
	if killed, err := m.Stop(ctx, "uefi1", false); err != nil || killed {
		t.Fatalf("stop: killed=%v err=%v", killed, err)
	}
	after, err := os.ReadFile(nv)
	if err != nil || len(after) != len(before) {
		t.Fatalf("the variable store changed size: %d -> %d (%v)", len(before), len(after), err)
	}
	if bytes.Equal(after, before) {
		t.Error("the variable store is as it was: the firmware did not write its boot entries to this VM's own copy")
	}
	if !bytes.Equal(template, mustRead(t, fw.Vars)) {
		t.Error("the shared template was written to")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
