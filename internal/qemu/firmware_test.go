package qemu

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFindFirmwareInQEMUsOwnDataDir(t *testing.T) {
	dir := t.TempDir()
	if _, ok := FindFirmware(dir); ok {
		t.Skip("this host has a system OVMF, which would be found anyway")
	}
	os.WriteFile(filepath.Join(dir, "edk2-x86_64-code.fd"), []byte("c"), 0o644)
	if _, ok := FindFirmware(dir); ok {
		t.Fatal("code without vars was taken: the two must come as a pair")
	}
	os.WriteFile(filepath.Join(dir, "edk2-x86_64-vars.fd"), []byte("v"), 0o644)
	f, ok := FindFirmware(dir)
	if !ok || f.Code != filepath.Join(dir, "edk2-x86_64-code.fd") || f.Vars != filepath.Join(dir, "edk2-x86_64-vars.fd") {
		t.Fatalf("got %+v, %v", f, ok)
	}
	if !f.Usable() || (Firmware{Code: f.Code}).Usable() || (Firmware{}).Usable() {
		t.Error("Usable is wrong")
	}
}

func TestDataDirs(t *testing.T) {
	for in, want := range map[string][]string{
		"-L /a -L /b":       {"/a", "/b"},
		"-L/c -machine q35": {"/c"},
		"-machine q35":      nil,
		"-L":                nil,
	} {
		if got := DataDirs(strings.Fields(in)); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
}

func TestTheSMMBuildIsPreferredAndEnrollmentIsOptional(t *testing.T) {
	d := t.TempDir()
	for _, f := range []string{"edk2-x86_64-code.fd", "edk2-x86_64-secure-code.fd", "edk2-x86_64-vars.fd"} {
		os.WriteFile(filepath.Join(d, f), []byte("x"), 0o644)
	}
	fw, ok := FindFirmware(d)
	if !ok || filepath.Base(fw.Code) != "edk2-x86_64-secure-code.fd" || !fw.SMM() {
		t.Fatalf("%+v, %v: where both builds exist the SMM one is the default (it is also what lets CPUs be hot-added)", fw, ok)
	}
	if fw.SecureBootReady() {
		t.Error("QEMU's own template has no keys enrolled: Secure Boot cannot be enforced with it")
	}
	fw.SecureVars = filepath.Join(d, "enrolled.fd")
	if fw.SecureBootReady() {
		t.Error("a template that does not exist is not ready")
	}
	os.WriteFile(fw.SecureVars, []byte("x"), 0o644)
	if !fw.SecureBootReady() {
		t.Error("an SMM build with an enrolled template is")
	}
	if (Firmware{Code: "/x/OVMF_CODE.fd", SecureVars: fw.SecureVars}).SecureBootReady() {
		t.Error("a build without SMM cannot enforce Secure Boot, keys or not")
	}
}

func TestTPMArguments(t *testing.T) {
	s := vm()
	s.TPMSocket = "/run/baryon/instances/web1/swtpm.sock"
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	for _, want := range []string{"-chardev socket,id=chrtpm,path=/run/baryon/instances/web1/swtpm.sock", "-tpmdev emulator,id=tpm0,chardev=chrtpm", "-device tpm-crb,tpmdev=tpm0"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	m := microvm()
	m.TPMSocket = s.TPMSocket
	if _, err := m.Args(); err == nil {
		t.Error("a TPM on a microVM")
	}
	rel := vm()
	rel.TPMSocket = "swtpm.sock"
	if _, err := rel.Args(); err == nil {
		t.Error("a relative socket path")
	}
}
