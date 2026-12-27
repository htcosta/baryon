//go:build integration

package image

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRealImageKernelExtraction reads a real cloud image: BARYON_GOLDEN is its qcow2, BARYON_QEMU_IMG qemu-img.
func TestRealImageKernelExtraction(t *testing.T) {
	golden, qimg := os.Getenv("BARYON_GOLDEN"), os.Getenv("BARYON_QEMU_IMG")
	if golden == "" || qimg == "" {
		t.Skip("set BARYON_GOLDEN and BARYON_QEMU_IMG")
	}
	dir := t.TempDir()
	b, err := extractBoot(context.Background(), qimg, golden, dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("boot = %+v", b)
	if b.Initrd == "" || b.RootPart < 1 || b.Version == "" {
		t.Fatalf("boot = %+v", b)
	}
	kernel, err := os.Open(filepath.Join(dir, b.Kernel))
	if err != nil {
		t.Fatal(err)
	}
	defer kernel.Close()
	head := make([]byte, 2)
	if _, err := io.ReadFull(kernel, head); err != nil || string(head) != "MZ" { // x86 bzImage with the EFI stub
		t.Fatalf("kernel starts with %q, %v", head, err)
	}
	for _, f := range []string{b.Kernel, b.Initrd} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Size() < 1<<20 {
			t.Fatalf("%s: %v %v", f, fi, err)
		}
	}
	// The same files taken out by other means must be identical, byte for byte.
	for env, got := range map[string]string{"BARYON_KERNEL": b.Kernel, "BARYON_INITRD": b.Initrd} {
		ref := os.Getenv(env)
		if ref == "" {
			continue
		}
		want, err := os.ReadFile(ref)
		if err != nil {
			t.Fatal(err)
		}
		have, err := os.ReadFile(filepath.Join(dir, got))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(have, want) {
			t.Errorf("%s: extracted %s differs from %s", env, got, ref)
		}
	}
}

// TestRealAlmaKernelExtraction reads AlmaLinux's image, whose /boot and root file systems are XFS. BARYON_ALMA is its
// qcow2.
func TestRealAlmaKernelExtraction(t *testing.T) {
	alma, qimg := os.Getenv("BARYON_ALMA"), os.Getenv("BARYON_QEMU_IMG")
	if alma == "" || qimg == "" {
		t.Skip("set BARYON_ALMA and BARYON_QEMU_IMG")
	}
	dir := t.TempDir()
	b, err := extractBoot(context.Background(), qimg, alma, dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("boot = %+v", b)
	if b.Initrd == "" || b.RootPart < 1 || b.Version == "" || !strings.Contains(b.Version, "el9") {
		t.Fatalf("boot = %+v", b)
	}
	kernel, err := os.Open(filepath.Join(dir, b.Kernel))
	if err != nil {
		t.Fatal(err)
	}
	defer kernel.Close()
	head := make([]byte, 2)
	if _, err := io.ReadFull(kernel, head); err != nil || string(head) != "MZ" {
		t.Fatalf("kernel starts with %q, %v", head, err)
	}
	for _, f := range []string{b.Kernel, b.Initrd} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Size() < 1<<20 {
			t.Fatalf("%s: %v %v", f, fi, err)
		}
	}
}
