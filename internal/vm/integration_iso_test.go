//go:build integration

package vm

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

// driveFile asks QEMU what is in the CD-ROM drive: the file, or "" for none.
func driveFile(t *testing.T, m *Manager, name string) string {
	t.Helper()
	m.mu.Lock()
	p := m.running[name]
	m.mu.Unlock()
	var blocks []struct {
		Device   string `json:"device"`
		Qdev     string `json:"qdev"`
		Inserted *struct {
			File string `json:"file"`
		} `json:"inserted"`
	}
	if err := p.mon.Load().Execute(context.Background(), "query-block", nil, &blocks); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if strings.Contains(b.Qdev, qemu.CDROMID) || b.Device == "cd0" {
			if b.Inserted == nil {
				return ""
			}
			return b.Inserted.File
		}
	}
	t.Fatalf("no CD-ROM drive among %+v", blocks)
	return ""
}

// TestRealISOAttachEject changes the medium of a running q35 VM through the Manager and checks
// with QEMU itself what is in the drive. Same environment as TestRealCloudInit; BARYON_ISO is any ISO.
func TestRealISOAttachEject(t *testing.T) {
	m, storage := realManager(t)
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	iso := needEnv(t, "BARYON_ISO")
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "iso1", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 2, Memory: 1 * instance.GiB}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "iso1"); err != nil {
		t.Fatal(err)
	}
	defer m.Stop(ctx, "iso1", true)

	if got := driveFile(t, m, "iso1"); got != "" {
		t.Fatalf("a new VM has %q in its drive", got)
	}
	if _, err := m.AttachISO(ctx, "iso1", iso); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if got := driveFile(t, m, "iso1"); got != iso {
		t.Fatalf("after attach the drive holds %q, want %q", got, iso)
	}
	// Replacing it while one is in works, and so does ejecting twice in a row being an error the second time.
	other := os.Getenv("BARYON_ISO2")
	if other == "" {
		other = iso
	}
	if _, err := m.AttachISO(ctx, "iso1", other); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if _, err := m.EjectISO(ctx, "iso1"); err != nil {
		t.Fatalf("eject: %v", err)
	}
	if got := driveFile(t, m, "iso1"); got != "" {
		t.Fatalf("after eject the drive holds %q", got)
	}
	if _, err := m.EjectISO(ctx, "iso1"); err == nil {
		t.Error("ejecting an empty drive was not reported")
	}
	if _, err := m.AttachISO(ctx, "iso1", iso); err != nil {
		t.Fatalf("attach again into an empty drive: %v", err)
	}
	if got := driveFile(t, m, "iso1"); got != iso {
		t.Fatalf("drive holds %q", got)
	}
}
