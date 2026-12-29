//go:build e2e

package e2e

import (
	"path/filepath"
	"testing"
	"time"
)

func testFirmware(t *testing.T) {
	ensureImage(t, "debian-13")

	t.Run("uefi, secure boot and tpm", func(t *testing.T) {
		cleanup(t, "sb")
		bn(t, "launch", "sb", "--image", "debian-13", "--firmware", "uefi", "--secure-boot", "--tpm", "--agent")
		waitAgent(t, "sb")
		if got := guest(t, "sb", "test -d /sys/firmware/efi && echo efi; test -e /dev/tpm0 && echo tpm; od -An -tu1 /sys/firmware/efi/efivars/SecureBoot-* | awk '{print $NF}'"); got != "efi\ntpm\n1" {
			t.Errorf("uefi, tpm and secure boot in the guest: %q", got)
		}
	})

	t.Run("bios, linked", func(t *testing.T) {
		cleanup(t, "bios")
		bn(t, "launch", "bios", "--image", "debian-13", "--firmware", "bios", "--linked", "--agent")
		waitAgent(t, "bios")
		if got := guest(t, "bios", "test -d /sys/firmware/efi && echo efi || echo bios"); got != "bios" {
			t.Errorf("--firmware bios: %s", got)
		}
		contains(t, "a linked clone's disk", sh(t, "qemu-img", "info", "-U", filepath.Join(storage(t), "instances/bios/disk.qcow2")), "backing file")
	})

	t.Run("install iso", func(t *testing.T) {
		cleanup(t, "inst")
		bn(t, "launch", "inst", "--iso", filepath.Join(dataDir, "alpine.iso"), "--disk", "1GiB")
		if !info(t, "inst").ISOAttached {
			t.Fatal("the instance starts without its ISO")
		}
		c := attach(t, "console", "inst")
		c.expect(t, 10*time.Minute, "localhost login:")
		c.send(t, "root\r")
		c.expect(t, time.Minute, "localhost:~#")
		c.send(t, "reboot\r")
		// The ISO goes with the first reboot; what boots then is the empty disk.
		eventually(t, 5*time.Minute, "the ISO is ejected", func() error {
			if i := info(t, "inst"); i.ISOAttached {
				return errText("still attached: " + i.ISO)
			}
			return nil
		})
		c.detach(t)
	})
}
