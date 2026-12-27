//go:build integration

package vm

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

// hwLoop is a cloud-init command that prints what the guest sees of its hardware to the console every few seconds.
const hwLoop = "#cloud-config\nruncmd:\n  - [ sh, -c, \"(while :; do echo BARYONHW memkb=$(awk '/MemTotal/{print $2}' /proc/meminfo) disk=$(blockdev --getsize64 /dev/vda) data=$(ls /dev/disk/by-id 2>/dev/null | grep -c virtio-data) ifs=$(ls /sys/class/net | wc -l) end; sleep 4; done) > /dev/console 2>&1 &\" ]\n"

var hwRe = regexp.MustCompile(`BARYONHW memkb=(\d+) disk=(\d+) data=(\d+) ifs=(\d+) end`)

type hw struct{ memKB, disk, data, ifs int64 }

// seeHW reads the console until the guest's hardware satisfies ok, and returns the last reading.
func seeHW(t *testing.T, m *Manager, name string, d time.Duration, ok func(hw) bool) hw {
	t.Helper()
	s, err := m.Console(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var buf []byte
	var last hw
	deadline := time.After(d)
	for {
		select {
		case b, open := <-s.Out():
			if !open {
				t.Fatalf("console ended: %v", s.Err())
			}
			buf = append(buf, b...)
			if all := hwRe.FindAllSubmatch(buf, -1); len(all) > 0 {
				x := all[len(all)-1]
				fmt.Sscan(string(x[1]), &last.memKB)
				fmt.Sscan(string(x[2]), &last.disk)
				fmt.Sscan(string(x[3]), &last.data)
				fmt.Sscan(string(x[4]), &last.ifs)
				if ok(last) {
					return last
				}
			}
		case <-deadline:
			t.Fatalf("timed out; the guest last showed %+v", last)
		}
	}
}

// TestRealGuestSeesHotPluggedMemoryDiskAndInterfaces starts a real Debian VM (q35, UEFI) and changes it while it runs:
// more memory, a bigger disk, then an extra disk and an extra interface plugged in, then taken out again. The guest's
// own kernel has to see every one of them. (CPUs are not here: this guest kernel does not take hot-added CPUs.)
func TestRealGuestSeesHotPluggedMemoryDiskAndInterfaces(t *testing.T) {
	m, storage := realManager(t)
	if os.Getenv("BARYON_TEST_FIRMWARE") != "bios" {
		fw, ok := qemu.FindFirmware(qemu.DataDirs(m.cfg.QEMUArgs)...)
		if !ok {
			t.Skip("no OVMF found")
		}
		m.cfg.Firmware = fw
		t.Logf("firmware %s (SMM: %v)", fw.Code, fw.SMM())
	}
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "hot1", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 1, Memory: 1 * instance.GiB,
		CloudInit: &instance.CloudInit{UserData: hwLoop}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "hot1"); err != nil {
		t.Fatal(err)
	}
	before := seeHW(t, m, "hot1", 14*time.Minute, func(h hw) bool { return h.memKB > 0 })
	t.Logf("before:          %+v", before)

	inst, _ := m.Get("hot1")
	spec := inst.Spec
	spec.Memory, spec.Disk = 2*instance.GiB, instance.Size(before.disk+(2<<30))
	res, err := m.Update(ctx, "hot1", spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disk,memory" || res.RestartRequired {
		t.Fatalf("grow: %+v, %v", res, err)
	}
	grown := seeHW(t, m, "hot1", 3*time.Minute, func(h hw) bool { return h.memKB > before.memKB+800*1024 && h.disk > before.disk })
	t.Logf("memory and disk: %+v", grown)

	spec.Disks = []instance.Disk{{Name: "data", Size: instance.GiB}}
	spec.NICs = []instance.NIC{{Network: "user"}}
	res, err = m.Update(ctx, "hot1", spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disks,nics" || res.RestartRequired {
		t.Fatalf("plug in: %+v, %v", res, err)
	}
	plugged := seeHW(t, m, "hot1", 3*time.Minute, func(h hw) bool { return h.data == 1 && h.ifs == grown.ifs+1 })
	t.Logf("disk and nic in: %+v", plugged)

	spec.Disks, spec.NICs = nil, nil
	res, err = m.Update(ctx, "hot1", spec, false)
	if err != nil || strings.Join(res.Applied, ",") != "disks,nics" {
		t.Fatalf("take out: %+v, %v", res, err)
	}
	out := seeHW(t, m, "hot1", 3*time.Minute, func(h hw) bool { return h.data == 0 && h.ifs == grown.ifs })
	t.Logf("both out again:  %+v", out)
	m.Stop(ctx, "hot1", true)
}
