package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

func withSecureFirmware(t *testing.T, e *env) qemu.Firmware {
	t.Helper()
	dir := t.TempDir()
	fw := qemu.Firmware{Code: filepath.Join(dir, "OVMF_CODE.secboot.fd"), Vars: filepath.Join(dir, "VARS.fd"), SecureVars: filepath.Join(dir, "VARS.ms.fd")}
	os.WriteFile(fw.Code, []byte("smm firmware code"), 0o644)
	os.WriteFile(fw.Vars, []byte("empty variable store"), 0o644)
	os.WriteFile(fw.SecureVars, []byte("variable store with keys"), 0o644)
	e.m.cfg.Firmware = fw
	return fw
}

func TestASecureBootVMStartsFromTheStoreWithKeysAndCannotChangeThat(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	fw := withSecureFirmware(t, e)
	ctx := context.Background()
	inst, err := e.m.Create(ctx, instance.Spec{Name: "sb1", Image: "debian-13", SecureBoot: true})
	if err != nil || inst.Firmware != instance.FirmwareUEFI || !inst.SecureBoot {
		t.Fatalf("%+v, %v", inst, err)
	}
	dir, _ := e.m.store.Dir("sb1")
	if got, _ := os.ReadFile(filepath.Join(dir, "nvram.fd")); string(got) != "variable store with keys" {
		t.Errorf("nvram.fd = %q: a Secure Boot VM must start from the template with keys", got)
	}
	plain, _ := e.m.Create(ctx, instance.Spec{Name: "plain1", Image: "debian-13"})
	pdir, _ := e.m.store.Dir("plain1")
	if got, _ := os.ReadFile(filepath.Join(pdir, "nvram.fd")); string(got) != "empty variable store" || plain.SecureBoot {
		t.Errorf("a VM without Secure Boot got %q", got)
	}
	e.m.Start(ctx, "sb1")
	log := e.fakeLogText()
	for _, want := range []string{"smm=on", "readonly=on,file=" + fw.Code, "property=secure,value=on"} {
		if !strings.Contains(log, want) {
			t.Errorf("QEMU lacks %q:\n%s", want, log)
		}
	}
	e.m.Stop(ctx, "sb1", false)
	// What was decided at creation stays: turning it off would hand a different variable store to an installed system.
	spec := inst.Spec
	spec.SecureBoot = true
	if res, err := update(t, e, spec, false); err != nil || len(res.Changed) != 0 {
		t.Errorf("same: %+v, %v", res, err)
	}
	spec = plain.Spec
	spec.SecureBoot = true
	if _, err := update(t, e, spec, false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "secure_boot") {
		t.Errorf("turning it on later: %v", err)
	}
}

func TestSecureBootWithoutTheFirmwareForItSaysWhatToInstall(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	withFirmware(t, e) // UEFI, but no SMM build and no keys
	_, err := e.m.Create(context.Background(), instance.Spec{Name: "sb1", Image: "debian-13", SecureBoot: true})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "OVMF_VARS_4M.ms.fd") || !strings.Contains(err.Error(), "secure_vars") {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.m.Get("sb1"); err == nil {
		t.Error("a refused create left a record")
	}
	if _, err := e.m.Create(context.Background(), instance.Spec{Name: "sb2", Image: "debian-13", SecureBoot: true, Firmware: instance.FirmwareBIOS}); !errors.Is(err, ErrInvalid) {
		t.Errorf("secure boot with BIOS: %v", err)
	}
}

// fakeSwtpm is a stand-in for the software TPM: it makes the control socket's file and stays until killed.
func fakeSwtpm(t *testing.T, behaviour string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "swtpm")
	script := `#!/bin/sh
case "$behaviour" in x) ;; esac
sock=""
for a in "$@"; do case "$a" in type=unixio,path=*) sock="${a#type=unixio,path=}";; esac; done
echo "$@" > "$(dirname "$sock")/swtpm.args"
echo $$ > "$(dirname "$sock")/swtpm.pid"
` + behaviour
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestATPMIsStartedBeforeQEMUKeptInTheInstanceDirectoryAndStoppedWithIt(t *testing.T) {
	e := newEnv(t, "")
	e.m.cfg.SwtpmBin = fakeSwtpm(t, `touch "$sock"; sleep 60`)
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.TPM = true
	if res, err := update(t, e, spec, false); err != nil || strings.Join(res.Changed, ",") != "tpm" {
		t.Fatalf("%+v, %v", res, err)
	}
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	run := e.m.runtimeDir("web1")
	dir, _ := e.m.store.Dir("web1")
	args, _ := os.ReadFile(filepath.Join(run, "swtpm.args"))
	for _, want := range []string{"socket", "--tpm2", "--terminate", "dir=" + filepath.Join(dir, "tpm"), "type=unixio,path=" + filepath.Join(run, "swtpm.sock")} {
		if !strings.Contains(string(args), want) {
			t.Errorf("swtpm was run with %q, lacking %q", args, want)
		}
	}
	if st, err := os.Stat(filepath.Join(dir, "tpm")); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("the TPM state directory: %v %v", st, err)
	}
	log := e.fakeLogText()
	for _, want := range []string{"-tpmdev emulator,id=tpm0,chardev=chrtpm", "-device tpm-crb,tpmdev=tpm0", "path=" + filepath.Join(run, "swtpm.sock")} {
		if !strings.Contains(log, want) {
			t.Errorf("QEMU lacks %q:\n%s", want, log)
		}
	}
	pidBytes, _ := os.ReadFile(filepath.Join(run, "swtpm.pid"))
	pid := atoiOr(string(pidBytes), 0)
	if pid == 0 || syscall.Kill(pid, 0) != nil {
		t.Fatalf("swtpm is not running (pid %q)", pidBytes)
	}
	if _, err := e.m.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "swtpm to be stopped with the guest", func() bool {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		b, _ := os.ReadFile("/proc/" + string(pidBytes[:len(pidBytes)-1]) + "/stat") // a zombie counts as gone
		return strings.Contains(string(b), ") Z")
	})
}

func TestAMissingOrFailingSwtpmFailsTheStartWithTheReason(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	spec := same("web1")
	spec.TPM = true
	update(t, e, spec, false)

	e.m.cfg.SwtpmBin = "/nonexistent/swtpm"
	err := e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "install swtpm") {
		t.Fatalf("missing: %v", err)
	}
	e.m.cfg.SwtpmBin = fakeSwtpm(t, `echo "cannot set up the TPM" >&2; exit 1`)
	err = e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "swtpm exited at once") {
		t.Fatalf("failing: %v", err)
	}
	if e.m.isRunning("web1") || e.fakeLogText() != "" {
		t.Error("QEMU was started without its TPM")
	}
	time.Sleep(10 * time.Millisecond)
}

func TestTPMAndSecureBootAreOnlyForVMs(t *testing.T) {
	for name, s := range map[string]instance.Spec{
		"microvm tpm": {Name: "m", Kind: instance.KindMicroVM, Image: "x", Kernel: "/k", TPM: true},
		"container":   {Name: "c", Kind: instance.KindContainer, Image: "alpine:3", SecureBoot: true},
	} {
		if err := s.WithDefaults().Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
