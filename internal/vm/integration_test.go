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

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/image"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

// These drive a real QEMU through the Manager. They need the same environment as the tests in
// internal/qemu (BARYON_QEMU, BARYON_QEMU_IMG, BARYON_QEMU_DATADIR, BARYON_GOLDEN, BARYON_KERNEL, BARYON_INITRD,
// BARYON_ISO) and run under TCG when /dev/kvm is missing:
//
//	go test -tags integration -timeout 25m -run 'TestReal' ./internal/vm/
func realManager(t *testing.T) (*Manager, string) {
	t.Helper()
	bin := os.Getenv("BARYON_QEMU")
	if bin == "" {
		t.Skip("BARYON_QEMU not set")
	}
	storage := t.TempDir()
	cfg := Config{
		StorageRoot: storage, RuntimeDir: shortDir(t), QEMUBin: bin,
		QEMUImg: disk.QemuImg{Bin: os.Getenv("BARYON_QEMU_IMG")}, Accel: qemu.AccelTCG,
		StopGrace: 3 * time.Minute, Logf: t.Logf,
	}
	if d := os.Getenv("BARYON_QEMU_DATADIR"); d != "" {
		cfg.QEMUArgs = []string{"-L", d}
	}
	m := New(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, i := range mustList(m) {
			m.Stop(ctx, i.Name, true)
		}
	})
	return m, storage
}

func mustList(m *Manager) []*Info { l, _ := m.List(); return l }

func needEnv(t *testing.T, k string) string {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		t.Skipf("%s not set", k)
	}
	return v
}

// golden registers an existing qcow2 as an image of the store, without copying it.
func golden(t *testing.T, storage, name, qcow2 string) {
	t.Helper()
	dir := filepath.Join(storage, "images", name, "real00000000")
	os.MkdirAll(dir, 0o755)
	if err := os.Symlink(qcow2, filepath.Join(dir, "disk.qcow2")); err != nil {
		t.Fatal(err)
	}
	meta, _ := yaml.Marshal(image.Meta{Name: name, Tag: "real00000000", FetchedAt: time.Now()})
	os.WriteFile(filepath.Join(dir, "image.yaml"), meta, 0o644)
}

// goldenWithKernel is golden plus the image's own kernel and initrd, extracted the way import does.
func goldenWithKernel(t *testing.T, storage, name, qcow2, qemuImg string) {
	t.Helper()
	golden(t, storage, name, qcow2)
	m, err := (&image.Store{Root: storage}).ExtractBoot(context.Background(), name, qemuImg, t.Logf)
	if err != nil || m.Boot == nil {
		t.Fatalf("extract the kernel: %+v, %v", m, err)
	}
}

func waitConsole(t *testing.T, m *Manager, name, want string, d time.Duration) {
	t.Helper()
	consoleUntil(t, m, name, want, d)
}

// consoleUntil reads the serial console, through the daemon's own console hub (it holds the one
// connection QEMU's serial socket allows), until want appears, and returns everything read.
func consoleUntil(t *testing.T, m *Manager, name, want string, d time.Duration) string {
	t.Helper()
	var s *ConsoleSession
	waitFor(t, "the console", func() bool {
		var err error
		s, err = m.Console(name, true)
		return err == nil
	})
	defer s.Close()
	var out bytes.Buffer
	deadline := time.After(d)
	// Only the new chunk (and as much before it as a match could start in) is searched: searching the
	// whole buffer after every chunk is quadratic, and a firmware that redraws a screen of escape
	// sequences makes megabytes. A viewer that cannot keep up is cut off, and rightly.
	for found := false; !found; {
		select {
		case b, ok := <-s.Out():
			if !ok {
				t.Fatalf("console of %s ended (%v) before %q; tail: %s", name, s.Err(), want, tail(out.String()))
			}
			from := max(0, out.Len()-len(want)+1)
			out.Write(b)
			found = bytes.Contains(out.Bytes()[from:], []byte(want))
		case <-deadline:
			t.Fatalf("no %q on the console of %s within %s; tail: %s", want, name, d, tail(out.String()))
		}
	}
	return out.String()
}

func tail(s string) string {
	if len(s) > 800 {
		return "..." + s[len(s)-800:]
	}
	return s
}

func TestRealMicroVMLifecycle(t *testing.T) {
	m, storage := realManager(t)
	// No kernel, initrd or command line: the microVM boots the kernel taken out of the image.
	goldenWithKernel(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"), needEnv(t, "BARYON_QEMU_IMG"))
	ctx := context.Background()

	inst, err := m.Create(ctx, instance.Spec{
		Name: "micro1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked,
		CPUs: 4, Memory: 1 * instance.GiB,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("created %s mac %s tag %s kernel %s cmdline %q", inst.Name, inst.MAC, inst.ImageTag, inst.Kernel, inst.Cmdline)

	events, cancel := m.Subscribe()
	defer cancel()
	start := time.Now()
	if err := m.Start(ctx, "micro1"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, "started")
	waitConsole(t, m, "micro1", "login:", 10*time.Minute)
	t.Logf("login prompt %s after start", time.Since(start).Round(time.Second))

	// Keystrokes reach the guest: Enter at the login prompt makes getty print the prompt again.
	typed, err := m.Console("micro1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := typed.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	var echoed strings.Builder
	timeout := time.After(30 * time.Second)
	for !strings.Contains(echoed.String(), "login:") {
		select {
		case b, ok := <-typed.Out():
			if !ok {
				t.Fatalf("console ended (%v) after a keystroke", typed.Err())
			}
			echoed.Write(b)
		case <-timeout:
			t.Fatalf("the guest did not print a new login prompt after Enter; got %q", echoed.String())
		}
	}
	typed.Close()

	killed, err := m.Stop(ctx, "micro1", false)
	if err != nil || killed {
		t.Fatalf("Stop = killed %v, %v: a Debian guest must honour ACPI powerdown", killed, err)
	}
	ev := waitEvent(t, events, "stopped")
	t.Logf("stopped: %q after %s", ev.Detail, time.Since(start).Round(time.Second))
	if got, _ := m.Get("micro1"); got.State != StateStopped {
		t.Errorf("state = %s", got.State)
	}
	if err := m.Delete("micro1"); err != nil {
		t.Error(err)
	}
}

func TestRealISOInstallEjectsTheISO(t *testing.T) {
	m, _ := realManager(t)
	ctx := context.Background()
	inst, err := m.Create(ctx, instance.Spec{Name: "inst1", ISO: needEnv(t, "BARYON_ISO"), Disk: 1 * instance.GiB, Memory: 512 * instance.MiB, CPUs: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !inst.ISOAttached {
		t.Fatal("a new ISO install must start with the ISO attached")
	}
	events, cancel := m.Subscribe()
	defer cancel()
	if err := m.Start(ctx, "inst1"); err != nil {
		t.Fatal(err)
	}
	waitConsole(t, m, "inst1", "login:", 8*time.Minute)
	if i, _ := m.store.Get("inst1"); !i.ISOAttached {
		t.Fatal("the ISO must stay attached while the installer runs")
	}

	// The installer finishes and reboots.
	if err := m.running["inst1"].mon.Load().Execute(ctx, "system_reset", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, "iso-ejected")
	if i, _ := m.store.Get("inst1"); i.ISOAttached {
		t.Error("the ISO must be recorded as gone")
	}
	var blocks []struct {
		Device   string `json:"device"`
		Inserted any    `json:"inserted"`
	}
	if err := m.running["inst1"].mon.Load().Execute(ctx, "query-block", nil, &blocks); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if strings.Contains(b.Device, "cd0") && b.Inserted != nil {
			t.Errorf("the medium is still inserted: %+v", b)
		}
	}
	if _, err := m.Stop(ctx, "inst1", true); err != nil {
		t.Fatal(err)
	}
}

// TestRealCloudInit boots a golden image with a seed and checks that cloud-init found it: the
// hostname comes from meta-data, the ssh key was installed for the default user, user-data ran,
// and a second boot of the same instance does not run first-boot modules again.
func TestRealCloudInit(t *testing.T) {
	m, storage := realManager(t)
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	ctx := context.Background()

	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHeyKLWHP3cOBRUqtuhn0i3wg9cgZWrLcVbBmb25qQbT baryon-test-key"
	if _, err := m.Create(ctx, instance.Spec{
		Name: "ci1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked,
		CPUs: 4, Memory: 1 * instance.GiB, Kernel: needEnv(t, "BARYON_KERNEL"), Initrd: needEnv(t, "BARYON_INITRD"),
		Cmdline: "console=ttyS0 root=/dev/vda1 rootwait ro",
		CloudInit: &instance.CloudInit{
			SSHKeys:  []string{key},
			UserData: "#cloud-config\nruncmd:\n  - [ sh, -c, \"echo BARYONCI host=$(hostname) keys=$(grep -c baryon-test-key /home/debian/.ssh/authorized_keys) > /dev/console\" ]\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	events, cancel := m.Subscribe()
	defer cancel()

	if err := m.Start(ctx, "ci1"); err != nil {
		t.Fatal(err)
	}
	consoleUntil(t, m, "ci1", "BARYONCI host=ci1 keys=1", 12*time.Minute)
	if killed, err := m.Stop(ctx, "ci1", false); err != nil || killed {
		t.Fatalf("Stop = %v, %v", killed, err)
	}
	waitEvent(t, events, "stopped")

	if err := m.Start(ctx, "ci1"); err != nil {
		t.Fatal(err)
	}
	second := consoleUntil(t, m, "ci1", "finished at", 12*time.Minute) // cloud-init's last line, after the user-data stage
	if strings.Contains(second, "BARYONCI") {
		t.Errorf("first-boot user-data ran again on the second boot (instance-id not stable?)")
	}
	m.Stop(ctx, "ci1", false)
}

// TestRealCloudInitFromAnISO is TestRealCloudInit on a QEMU without vvfat: the seed reaches the guest as an
// ISO 9660 image that baryon wrote itself, and cloud-init must find it by its label, read the Joliet names
// (user-data, meta-data) and act on them. The bigger the part of the writer a real kernel has read, the less
// the unit tests have to be trusted: a hostname from meta-data and a key and a command from user-data.
func TestRealCloudInitFromAnISO(t *testing.T) {
	m, storage := realManager(t)
	m.cfg.HasVVFAT = func(context.Context) (bool, error) { return false, nil }
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	ctx := context.Background()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHeyKLWHP3cOBRUqtuhn0i3wg9cgZWrLcVbBmb25qQbT baryon-test-key"
	if _, err := m.Create(ctx, instance.Spec{
		Name: "iso1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked,
		CPUs: 4, Memory: 1 * instance.GiB, Kernel: needEnv(t, "BARYON_KERNEL"), Initrd: needEnv(t, "BARYON_INITRD"),
		Cmdline: "console=ttyS0 root=/dev/vda1 rootwait ro",
		CloudInit: &instance.CloudInit{
			SSHKeys:  []string{key},
			UserData: "#cloud-config\nruncmd:\n  - [ sh, -c, \"echo BARYONISO host=$(hostname) keys=$(grep -c baryon-test-key /home/debian/.ssh/authorized_keys) > /dev/console\" ]\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "iso1"); err != nil {
		t.Fatal(err)
	}
	consoleUntil(t, m, "iso1", "BARYONISO host=iso1 keys=1", 12*time.Minute)
	if _, err := m.Stop(ctx, "iso1", true); err != nil {
		t.Fatal(err)
	}
}
