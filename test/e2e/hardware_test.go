//go:build e2e

package e2e

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/vm"
)

// diskBytes is the size the guest sees of the disk with this serial, 0 when there is none.
func diskBytes(t testing.TB, name, serial string) int64 {
	t.Helper()
	out := guest(t, name, "cat /sys/class/block/$(basename $(readlink -f /dev/disk/by-id/virtio-"+serial+"))/size 2>/dev/null || echo 0")
	n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		t.Fatalf("size of disk %s: %q", serial, out)
	}
	return n * 512
}

func eventuallyDisk(t testing.TB, name, serial string, size int64) {
	t.Helper()
	eventually(t, time.Minute, "disk "+serial+" in the guest", func() error {
		if got := diskBytes(t, name, serial); got != size {
			return errText("it is " + strconv.FormatInt(got, 10) + " bytes")
		}
		return nil
	})
}

const gib = int64(1 << 30)

func testHardware(t *testing.T) {
	ensureImage(t, "debian-13")
	cleanup(t, "hw")
	bn(t, "launch", "hw", "--image", "debian-13", "--cpus", "1", "--memory", "1GiB", "--disk", "6GiB", "--agent", "--no-start")
	if s := info(t, "hw").State; s != vm.StateStopped {
		t.Fatalf("launch --no-start: %s", s)
	}
	contains(t, "set on a stopped instance", bn(t, "set", "hw", "--max-cpus", "4", "--max-memory", "4GiB"), "changed")
	bn(t, "start", "hw")
	waitAgent(t, "hw")

	t.Run("set", func(t *testing.T) {
		contains(t, "set --memory", bn(t, "set", "hw", "--memory", "2GiB"), "in effect now", "memory")
		guestEventually(t, 2*time.Minute, "hw", `[ $(awk '/MemTotal/{print $2}' /proc/meminfo) -gt 1700000 ]`)
		contains(t, "set --memory again", bn(t, "set", "hw", "--memory", "2GiB"), "unchanged")
		contains(t, "set --disk", bn(t, "set", "hw", "--disk", "8GiB"), "in effect now", "disk")
		guestEventually(t, time.Minute, "hw", `[ $(cat /sys/class/block/vda/size) -eq 16777216 ]`)
		bnFail(t, "", "set", "hw", "--disk", "4GiB")
		bnFail(t, "nothing to change", "set", "hw")
		contains(t, "set --cpus", bn(t, "set", "hw", "--cpus", "2"), "changed", "cpus")
		bn(t, "stop", "hw")
		bn(t, "start", "hw")
		bn(t, "exec", "--wait", "10m", "hw", "true")
		if got := guest(t, "hw", "nproc"); got != "2" {
			t.Errorf("after a restart the guest has %s CPUs, not 2", got)
		}
	})

	t.Run("disks", func(t *testing.T) {
		contains(t, "disk add", bn(t, "disk", "add", "hw", "data", "--size", "1GiB"), "hw")
		eventuallyDisk(t, "hw", "data", gib)
		bn(t, "disk", "grow", "hw", "data", "2GiB")
		eventuallyDisk(t, "hw", "data", 2*gib)
		bnFail(t, "already has a disk", "disk", "add", "hw", "data", "--size", "1GiB")

		file := filepath.Join(scratch(t), "extra.qcow2")
		sh(t, "qemu-img", "create", "-q", "-f", "qcow2", file, "3G")
		bn(t, "disk", "add", "hw", "ro", "--path", file, "--format", "qcow2", "--read-only")
		eventuallyDisk(t, "hw", "ro", 3*gib)
		if got := guest(t, "hw", "cat /sys/class/block/$(basename $(readlink -f /dev/disk/by-id/virtio-ro))/ro"); got != "1" {
			t.Errorf("--read-only disk is writable in the guest: ro=%s", got)
		}
		contains(t, "disk list", bn(t, "disk", "list", "hw"), "data", "2GiB", file, "ro")
		bnFail(t, "", "disk", "grow", "hw", "ro", "4GiB")

		bn(t, "disk", "rm", "hw", "ro")
		bn(t, "disk", "remove", "hw", "data")
		eventuallyDisk(t, "hw", "data", 0)
		eventuallyDisk(t, "hw", "ro", 0)
		bnFail(t, "no extra disk", "disk", "rm", "hw", "data")
	})

	t.Run("nics", func(t *testing.T) {
		links := func() string { return guest(t, "hw", "ls /sys/class/net | grep -c '^en'") }
		contains(t, "nic add", bn(t, "nic", "add", "hw", "--network", "walled"), "hw")
		eventually(t, time.Minute, "a second interface", func() error {
			if n := links(); n != "2" {
				return errText(n + " interfaces")
			}
			return nil
		})
		contains(t, "nic list", bn(t, "nic", "list", "hw"), "default", "walled")
		bnFail(t, "already has an interface", "nic", "add", "hw", "--network", "walled")
		bn(t, "nic", "rm", "hw", "--network", "walled")
		eventually(t, time.Minute, "one interface again", func() error {
			if n := links(); n != "1" {
				return errText(n + " interfaces")
			}
			return nil
		})
	})

	t.Run("snapshots", func(t *testing.T) {
		guest(t, "hw", "echo before > /dev/shm/memory; echo before > /root/disk; sync")
		contains(t, "snapshot create", bn(t, "snapshot", "create", "hw", "s1", "--comment", "with memory"), "disks and memory")
		contains(t, "snapshot list", bn(t, "snapshot", "list", "hw"), "s1", "with memory")
		guest(t, "hw", "echo after > /dev/shm/memory; echo after > /root/disk; sync")
		contains(t, "snapshot restore", bn(t, "snapshot", "restore", "hw", "s1"), "restored")
		bn(t, "exec", "--wait", "5m", "hw", "true")
		if got := guest(t, "hw", "cat /dev/shm/memory /root/disk"); got != "before\nbefore" {
			t.Errorf("after restoring with memory: %q", got)
		}

		guest(t, "hw", "echo after > /root/disk; sync")
		bnFail(t, "running", "snapshot", "restore", "hw", "s1", "--disk-only")
		bn(t, "stop", "hw")
		bn(t, "snapshot", "restore", "hw", "s1", "--disk-only")
		bn(t, "start", "hw")
		bn(t, "exec", "--wait", "10m", "hw", "true")
		if got := guest(t, "hw", "cat /root/disk; ls /dev/shm/memory 2>/dev/null || echo rebooted"); got != "before\nrebooted" {
			t.Errorf("after restoring the disks only: %q", got)
		}

		bn(t, "snap", "create", "hw", "s2")
		bn(t, "snapshot", "delete", "hw", "s2")
		bn(t, "snapshot", "rm", "hw", "s1")
		if got := bn(t, "snapshot", "list", "hw"); strings.Contains(got, "s1") || strings.Contains(got, "s2") {
			t.Errorf("snapshots left after delete: %s", got)
		}
	})

	t.Run("iso", func(t *testing.T) {
		contains(t, "iso attach", bn(t, "iso", "attach", "hw", filepath.Join(dataDir, "alpine.iso")), "ISO attached")
		guestEventually(t, time.Minute, "hw", "blkid /dev/sr0 | grep -qi alpine")
		contains(t, "iso eject", bn(t, "iso", "eject", "hw"), "ISO ejected")
		guestEventually(t, time.Minute, "hw", "! blkid /dev/sr0")
	})
}
