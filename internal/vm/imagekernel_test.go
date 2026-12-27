package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/image"
	"github.com/htcosta/baryon/internal/instance"
)

// withBoot gives the seeded image a kernel and initrd, as import does.
func withBoot(t *testing.T, e *env, name string, boot *image.Boot, note string) string {
	t.Helper()
	dir := filepath.Join(e.storage, "images", name, "abc123abc123")
	for _, f := range []string{"vmlinuz", "initrd.img"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	meta, _ := yaml.Marshal(image.Meta{Name: name, Tag: "abc123abc123", Boot: boot, BootNote: note})
	os.WriteFile(filepath.Join(dir, "image.yaml"), meta, 0o644)
	return dir
}

func TestAMicroVMBootsItsImagesKernelWithoutBeingTold(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	dir := withBoot(t, e, "debian-13", &image.Boot{Version: "6.12", Kernel: "vmlinuz", Initrd: "initrd.img", RootPart: 1}, "")

	m, err := e.m.Create(context.Background(), instance.Spec{Name: "m1", Kind: instance.KindMicroVM, Image: "debian-13"})
	if err != nil {
		t.Fatal(err)
	}
	if m.Kernel != filepath.Join(dir, "vmlinuz") || m.Initrd != filepath.Join(dir, "initrd.img") ||
		m.Cmdline != "console=ttyS0 root=/dev/vda1 rootwait ro" {
		t.Fatalf("instance = kernel %q initrd %q cmdline %q", m.Kernel, m.Initrd, m.Cmdline)
	}

	// Naming a kernel wins; what is left empty is still the image's.
	own := filepath.Join(t.TempDir(), "mine")
	os.WriteFile(own, []byte("k"), 0o644)
	m2, err := e.m.Create(context.Background(), instance.Spec{Name: "m2", Kind: instance.KindMicroVM, Image: "debian-13", Kernel: own, Cmdline: "console=ttyS0"})
	if err != nil || m2.Kernel != own || m2.Initrd != "" || m2.Cmdline != "console=ttyS0" {
		t.Fatalf("own kernel: %+v, %v", m2, err)
	}
}

func TestApplyingTheSameMicroVMSpecAgainChangesNothing(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	withBoot(t, e, "debian-13", &image.Boot{Version: "6.12", Kernel: "vmlinuz", Initrd: "initrd.img", RootPart: 1}, "")
	spec := instance.Spec{Name: "m1", Kind: instance.KindMicroVM, Image: "debian-13"}
	if _, err := e.m.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	res, err := e.m.Update(context.Background(), "m1", spec, true)
	if err != nil || len(res.Changed) != 0 {
		t.Fatalf("changed = %v, %v: the resolved kernel must not look like a change", res, err)
	}
}

func TestAnImageWithoutAKernelSaysWhyAndLeavesNothingBehind(t *testing.T) {
	e := newEnv(t, "")
	needQemuImg(t, e)
	seedImage(t, e, "debian-13")
	withBoot(t, e, "debian-13", nil, "no kernel found in any ext4 file system of the image")
	_, err := e.m.Create(context.Background(), instance.Spec{Name: "m1", Kind: instance.KindMicroVM, Image: "debian-13"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no kernel found") || !strings.Contains(err.Error(), "--kernel") {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.m.Get("m1"); err == nil {
		t.Error("a refused create left a record")
	}
}
