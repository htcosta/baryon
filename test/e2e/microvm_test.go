//go:build e2e

package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

func testMicroVM(t *testing.T) {
	m := ensureImage(t, "debian-13")
	ensureImage(t, "almalinux-9")
	if m.Boot == nil {
		t.Fatalf("debian-13 has no kernel: %s", m.BootNote)
	}
	cleanup(t, "micro", "micro-kernel", "micro-alma")

	bn(t, "launch", "micro", "--microvm", "--image", "debian-13", "--agent")
	waitAgent(t, "micro")
	cmdline := guest(t, "micro", "cat /proc/cmdline")
	contains(t, "the default kernel command line", cmdline, "console=ttyS0", "root=")
	// A microvm has no PCI bus and no firmware tables of a PC.
	if got := guest(t, "micro", "ls /sys/bus/pci/devices | wc -l"); got != "0" {
		t.Errorf("a microvm with %s PCI devices", got)
	}
	contains(t, "info", bn(t, "info", "micro"), "microvm")
	contains(t, "logs", bn(t, "logs", "micro"), "Linux version")

	dir := filepath.Join(storage(t), "images/debian-13", m.Tag)
	bn(t, "launch", "micro-kernel", "--microvm", "--image", "debian-13", "--agent",
		"--kernel", filepath.Join(dir, m.Boot.Kernel), "--initrd", filepath.Join(dir, m.Boot.Initrd),
		"--cmdline", strings.TrimSpace(cmdline)+" baryon.e2e=given")
	waitAgent(t, "micro-kernel")
	contains(t, "--cmdline", guest(t, "micro-kernel", "cat /proc/cmdline"), "baryon.e2e=given")

	// AlmaLinux builds its kernel without virtio-mmio: a microVM of it is refused instead of left without a disk.
	bnFail(t, "virtio-mmio", "launch", "micro-alma", "--microvm", "--image", "almalinux-9")

	contains(t, "stop", bn(t, "stop", "micro", "micro-kernel"), "micro-kernel")
	contains(t, "start", bn(t, "start", "micro"), "started")
	bn(t, "exec", "--wait", "10m", "micro", "true")
}
