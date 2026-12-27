//go:build integration

package qemu

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/qmp"
)

// Boots a real microVM through disk, qemu and qmp. It needs QEMU and a Debian cloud image
// whose kernel and initrd were extracted from it, so it only runs on request:
//
//	BARYON_QEMU=... BARYON_QEMU_IMG=... BARYON_QEMU_DATADIR=... \
//	BARYON_GOLDEN=debian-13.qcow2 BARYON_KERNEL=vmlinuz BARYON_INITRD=initrd.img \
//	go test -tags integration -timeout 20m -run TestBootMicroVM ./internal/qemu/
//
// Without /dev/kvm the guest runs under TCG and boots in a few minutes.
func TestBootMicroVM(t *testing.T) {
	env := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			t.Skipf("%s not set", k)
		}
		return v
	}
	qemuBin, golden, kernel, initrd := env("BARYON_QEMU"), env("BARYON_GOLDEN"), env("BARYON_KERNEL"), env("BARYON_INITRD")
	accel := AccelTCG
	if _, err := os.Stat("/dev/kvm"); err == nil && os.Getenv("BARYON_FORCE_TCG") == "" {
		accel = AccelKVM
	}

	dir := t.TempDir()
	// Unix socket paths are limited to ~108 bytes; fall back to tmpfs when the temp dir is long.
	sockDir := dir
	if len(filepath.Join(dir, "serial.sock")) > 100 {
		var err error
		if sockDir, err = os.MkdirTemp("/dev/shm", "bn"); err != nil {
			t.Skipf("temp dir path too long for unix sockets and /dev/shm unusable: %v", err)
		}
		t.Cleanup(func() { os.RemoveAll(sockDir) })
	}
	ctx := context.Background()

	img := disk.QemuImg{Bin: os.Getenv("BARYON_QEMU_IMG")}
	diskPath := filepath.Join(dir, "disk.qcow2")
	if err := img.CloneLinked(ctx, golden, diskPath, 0); err != nil {
		t.Fatal(err)
	}

	spec := Spec{
		Name: "itest", MicroVM: true, Accel: accel, CPUs: 4, MemoryMiB: 1024,
		Disk: diskPath, Kernel: kernel, Initrd: initrd,
		Cmdline:   "console=ttyS0 root=/dev/vda1 rootwait ro",
		NICs:      []NIC{{MAC: "52:54:00:aa:bb:cc", User: true}},
		QMPSocket: filepath.Join(sockDir, "qmp.sock"), SerialSocket: filepath.Join(sockDir, "serial.sock"),
		PIDFile: filepath.Join(sockDir, "pid"),
	}
	args, err := spec.Args()
	if err != nil {
		t.Fatal(err)
	}
	if d := os.Getenv("BARYON_QEMU_DATADIR"); d != "" {
		args = append([]string{"-L", d}, args...)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(qemuBin, args...)
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })

	// Monitor.
	var mon *qmp.Client
	waitFor(t, 30*time.Second, "the QMP socket", func() bool {
		var err error
		mon, err = qmp.Dial(ctx, spec.QMPSocket)
		return err == nil
	}, &stderr)
	defer mon.Close()
	t.Logf("QEMU %s, accel %s", mon.Version, accel)

	var st struct {
		Status  string `json:"status"`
		Running bool   `json:"running"`
	}
	if err := mon.Execute(ctx, "query-status", nil, &st); err != nil || !st.Running {
		t.Fatalf("query-status = %+v, %v", st, err)
	}

	// Collect events in the background, as the daemon will.
	var mu sync.Mutex
	var events []qmp.Event
	go func() {
		for e := range mon.Events() {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}
	}()

	// Serial console: wait for the login prompt.
	var serial net.Conn
	waitFor(t, 30*time.Second, "the serial socket", func() bool {
		var err error
		serial, err = net.Dial("unix", spec.SerialSocket)
		return err == nil
	}, &stderr)
	defer serial.Close()
	var console bytes.Buffer
	start := time.Now()
	loginSeen := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		var once sync.Once
		for {
			n, err := serial.Read(buf)
			mu.Lock()
			console.Write(buf[:n])
			ok := bytes.Contains(console.Bytes(), []byte("login:"))
			mu.Unlock()
			if ok {
				once.Do(func() { close(loginSeen) })
			}
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-loginSeen:
		t.Logf("login prompt after %s", time.Since(start).Round(time.Second))
	case err := <-exited:
		mu.Lock()
		t.Fatalf("QEMU exited before the login prompt: %v\nstderr: %s\nconsole tail: %s", err, stderr.String(), tail(console.String()))
		mu.Unlock()
	case <-time.After(12 * time.Minute):
		mu.Lock()
		t.Fatalf("no login prompt; console tail: %s", tail(console.String()))
		mu.Unlock()
	}

	// ACPI powerdown: the guest shuts itself down and QEMU exits.
	if err := mon.Execute(ctx, "system_powerdown", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("QEMU exit: %v", err)
		}
	case <-time.After(5 * time.Minute):
		t.Fatal("the guest did not shut down after system_powerdown")
	}
	<-mon.Done()
	time.Sleep(200 * time.Millisecond) // let the collector drain the closed channel

	mu.Lock()
	defer mu.Unlock()
	var sawShutdown bool
	for _, e := range events {
		if e.Name == "SHUTDOWN" {
			var d struct {
				Guest  bool   `json:"guest"`
				Reason string `json:"reason"`
			}
			json.Unmarshal(e.Data, &d)
			t.Logf("SHUTDOWN guest=%v reason=%s", d.Guest, d.Reason)
			sawShutdown = d.Guest
		}
	}
	if !sawShutdown {
		names := []string{}
		for _, e := range events {
			names = append(names, e.Name)
		}
		t.Errorf("no guest SHUTDOWN event was delivered; events: %v", names)
	}
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 1500 {
		return "..." + s[len(s)-1500:]
	}
	return s
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool, stderr io.Reader) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			b, _ := io.ReadAll(stderr)
			t.Fatalf("timed out waiting for %s; QEMU stderr: %s", what, b)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Boots an installer ISO, resets the guest like an installer would after finishing, and
// checks that the second boot comes from the disk (-boot once=d) and that the ISO can be
// ejected over QMP. The disk is a bootable Debian image and the ISO is Alpine, so the banner
// tells which one booted; an empty disk would not do, because firmware falls back to the CD.
//
//	BARYON_QEMU=... BARYON_QEMU_IMG=... BARYON_QEMU_DATADIR=... BARYON_ISO=alpine-virt.iso BARYON_GOLDEN=debian.qcow2 \
//	go test -tags integration -timeout 20m -run TestISOBootsOnce ./internal/qemu/
func TestISOBootsOnce(t *testing.T) {
	qemuBin, iso, golden := os.Getenv("BARYON_QEMU"), os.Getenv("BARYON_ISO"), os.Getenv("BARYON_GOLDEN")
	if qemuBin == "" || iso == "" || golden == "" {
		t.Skip("BARYON_QEMU, BARYON_ISO and BARYON_GOLDEN not set")
	}
	dir := t.TempDir()
	sockDir := dir
	if len(filepath.Join(dir, "serial.sock")) > 100 {
		var err error
		if sockDir, err = os.MkdirTemp("/dev/shm", "bn"); err != nil {
			t.Skipf("no short socket dir: %v", err)
		}
		t.Cleanup(func() { os.RemoveAll(sockDir) })
	}
	ctx := context.Background()
	diskPath := filepath.Join(dir, "disk.qcow2")
	if err := (disk.QemuImg{Bin: os.Getenv("BARYON_QEMU_IMG")}).CloneLinked(ctx, golden, diskPath, 0); err != nil {
		t.Fatal(err)
	}
	spec := Spec{
		Name: "isotest", Accel: AccelTCG, CPUs: 2, MemoryMiB: 512, Disk: diskPath, ISO: iso, BootCD: true,
		NICs:      []NIC{{MAC: "52:54:00:aa:bb:dd", User: true}},
		QMPSocket: filepath.Join(sockDir, "qmp.sock"), SerialSocket: filepath.Join(sockDir, "serial.sock"),
	}
	args, err := spec.Args()
	if err != nil {
		t.Fatal(err)
	}
	if d := os.Getenv("BARYON_QEMU_DATADIR"); d != "" {
		args = append([]string{"-L", d}, args...)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(qemuBin, args...)
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	var mon *qmp.Client
	waitFor(t, 30*time.Second, "the QMP socket", func() bool {
		var err error
		mon, err = qmp.Dial(ctx, spec.QMPSocket)
		return err == nil
	}, &stderr)
	defer mon.Close()
	var serial net.Conn
	waitFor(t, 30*time.Second, "the serial socket", func() bool {
		var err error
		serial, err = net.Dial("unix", spec.SerialSocket)
		return err == nil
	}, &stderr)
	defer serial.Close()

	var mu sync.Mutex
	var console bytes.Buffer
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := serial.Read(buf)
			mu.Lock()
			console.Write(buf[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	seen := func(s string) bool { mu.Lock(); defer mu.Unlock(); return strings.Contains(console.String(), s) }
	reset := func() { mu.Lock(); console.Reset(); mu.Unlock() }

	var resets int
	var emu sync.Mutex
	go func() {
		for e := range mon.Events() {
			if e.Name == "RESET" {
				emu.Lock()
				resets++
				emu.Unlock()
			}
		}
	}()

	// 1. First boot comes from the ISO.
	waitFor(t, 8*time.Minute, "the installer to boot from the ISO (login prompt)", func() bool { return seen("login:") }, &stderr)
	if !seen("Alpine") {
		t.Errorf("the first boot did not come from the ISO; console: %s", tail(console.String()))
	}
	t.Log("first boot: ISO booted")

	// 2. The installer resets the guest. The disk must boot now, not the ISO again.
	reset()
	if err := mon.Execute(ctx, "system_reset", nil, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "the RESET event", func() bool { emu.Lock(); defer emu.Unlock(); return resets > 0 }, &stderr)
	deadline := time.Now().Add(8 * time.Minute)
	for !seen("Debian GNU/Linux") {
		if seen("Alpine") {
			t.Fatalf("after a reset the guest booted the ISO again; console: %s", tail(console.String()))
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a reset the guest booted neither the disk nor the ISO; console: %s", tail(console.String()))
		}
		time.Sleep(time.Second)
	}
	if seen("Alpine") {
		t.Errorf("both systems booted after the reset; console: %s", tail(console.String()))
	}
	t.Log("second boot: disk booted, ISO skipped")

	// 3. Eject the medium over QMP, as the daemon will after an install.
	if err := mon.Execute(ctx, "blockdev-open-tray", map[string]any{"id": CDROMID, "force": true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := mon.Execute(ctx, "blockdev-remove-medium", map[string]any{"id": CDROMID}, nil); err != nil {
		t.Fatal(err)
	}
	var blocks []struct {
		Device   string          `json:"device"`
		Inserted json.RawMessage `json:"inserted"`
	}
	if err := mon.Execute(ctx, "query-block", nil, &blocks); err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		t.Logf("block %s inserted=%s", b.Device, b.Inserted)
		if strings.Contains(b.Device, "cd0") && len(b.Inserted) > 0 && string(b.Inserted) != "null" {
			t.Errorf("the ISO is still inserted after blockdev-remove-medium: %s", b.Inserted)
		}
	}
}
