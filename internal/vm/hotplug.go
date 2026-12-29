package vm

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

const (
	hotplugTimeout = 30 * time.Second
	memBlock       = 128 << 20 // the unit Linux hot-adds memory in: a DIMM must be a multiple of it
	memSlots       = 8
	hotplugPorts   = 6
	maxAutoMemMult = 4
)

// headroom returns the room a VM is started with to grow while it runs: the CPU and memory ceilings, DIMM slots
// and the number of free PCIe root ports. A microVM has none of it (no ACPI, no PCI). All zero means no headroom.
//
// CPUs get headroom only where max_cpus asks for it. QEMU adds the CPU either way, but whether the guest uses it is
// up to its kernel: the Debian 13 cloud kernel (6.12) did not ("CPU topo: Allowing 1 present CPUs plus 0 hotplug
// CPUs", "ACPI: Unable to map lapic to logical cpu number"), in every machine and CPU model tried, with and
// without firmware, so by default a change in CPUs is made at the next start and says so, not claimed to be in effect.
// A VM booting with UEFI firmware that is not an SMM build gets none either: that firmware never sets up an added CPU.
func headroom(inst *instance.Instance, smmFirmware bool) (maxCPUs, maxMemMiB, slots, ports int) {
	if inst.Kind != instance.KindVM {
		return 0, 0, 0, 0
	}
	maxCPUs = max(inst.MaxCPUs, inst.CPUs)
	if inst.Firmware == instance.FirmwareUEFI && !smmFirmware {
		maxCPUs = inst.CPUs
	}
	mem := inst.Memory.MiB()
	maxMemMiB = inst.MaxMemory.MiB()
	if maxMemMiB == 0 {
		maxMemMiB = max(maxAutoMemMult*mem, mem+1024)
	}
	maxMemMiB = max(maxMemMiB, mem)
	if maxMemMiB > mem {
		slots = memSlots
	}
	return maxCPUs, maxMemMiB, slots, hotplugPorts
}

// diskTarget decides what Update does about spec.Disk: the size in bytes to grow the disk to, or 0 for nothing. A
// size below the disk's is an error, as is a size on an ISO install's disk that cannot be read.
func (m *Manager) diskTarget(ctx context.Context, name string, cur *instance.Instance, spec instance.Spec) (int64, error) {
	if spec.Disk == 0 || spec.Disk == cur.Disk {
		return 0, nil
	}
	dir, err := m.store.Dir(name)
	if err != nil {
		return 0, err
	}
	info, err := m.cfg.QEMUImg.Info(ctx, filepath.Join(dir, "disk.qcow2"))
	if err != nil {
		return 0, fmt.Errorf("read %s's disk: %w", name, err)
	}
	switch want := int64(spec.Disk); {
	case want < info.VirtualSize:
		return 0, fmt.Errorf("%w: the disk of %s is %s; it can be made bigger but not smaller (that would cut the guest's data off)",
			ErrInvalid, name, instance.Size(info.VirtualSize))
	case want == info.VirtualSize:
		return 0, nil
	default:
		return want, nil
	}
}

// growDisk makes the disk of an instance bigger: with the file itself when the guest is not running, and through
// the monitor of the running QEMU (which then tells the guest) when it is.
func (m *Manager) growDisk(ctx context.Context, name string, p *proc, size int64) error {
	dir, err := m.store.Dir(name)
	if err != nil {
		return err
	}
	if p != nil && p.mon.Load() != nil {
		cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
		defer cancel()
		return p.mon.Load().Execute(cctx, "block_resize", map[string]any{"node-name": qemu.SystemNode, "size": size}, nil)
	}
	return m.cfg.QEMUImg.Resize(ctx, filepath.Join(dir, "disk.qcow2"), size)
}

// applyLive puts the growth of a running VM into effect and returns the spec fields it applied. What it cannot do
// (the VM is not running or is a microVM, there is no headroom left, the guest asked for less) is left for the
// restart and is not an error. With dryRun nothing is changed and it says what would be applied.
func (m *Manager) applyLive(ctx context.Context, name string, cur, next *instance.Instance, diskTo int64, dryRun bool) ([]string, error) {
	m.mu.Lock()
	p := m.running[name]
	m.mu.Unlock()
	if p == nil || p.mon.Load() == nil {
		return nil, nil
	}
	var applied []string
	if diskTo > 0 {
		if !dryRun {
			if err := m.growDisk(ctx, name, p, diskTo); err != nil {
				return applied, fmt.Errorf("grow the disk of the running %s: %w", name, err)
			}
		}
		applied = append(applied, "disk")
	}
	if cur.Kind != instance.KindVM {
		return applied, nil // a microVM has no hotplug
	}
	mon := p.mon.Load()
	if next.CPUs > cur.CPUs {
		ok, err := hotAddCPUs(ctx, mon, next.CPUs, dryRun)
		if err != nil {
			return applied, fmt.Errorf("hot-add CPUs to %s: %w", name, err)
		}
		if ok {
			applied = append(applied, "cpus")
		}
	}
	if next.Memory > cur.Memory {
		ok, err := hotAddMemory(ctx, mon, int64(next.Memory), dryRun)
		if err != nil {
			return applied, fmt.Errorf("hot-add memory to %s: %w", name, err)
		}
		if ok {
			applied = append(applied, "memory")
		}
	}
	dir, _ := m.store.Dir(name)
	if !slices.Equal(cur.Disks, next.Disks) {
		ok, err := m.applyDisks(ctx, mon, dir, cur, next, dryRun)
		if err != nil {
			return applied, fmt.Errorf("change the disks of %s: %w", name, err)
		}
		if ok {
			applied = append(applied, "disks")
		}
	}
	if !slices.Equal(cur.NICs, next.NICs) {
		ok, err := m.applyNICs(ctx, mon, p, name, cur, next, dryRun)
		if err != nil {
			return applied, fmt.Errorf("change the network interfaces of %s: %w", name, err)
		}
		if ok {
			applied = append(applied, "nics")
		}
	}
	return applied, nil
}

// applyDisks makes the running guest's extra disks the ones in next: disks no longer there are detached (the
// guest must release them), new ones plugged in, and bigger ones grown. A change of a disk's path or mode, or a
// smaller size, cannot be made live and is left for the restart (false).
func (m *Manager) applyDisks(ctx context.Context, mon qmpClient, dir string, cur, next *instance.Instance, dryRun bool) (bool, error) {
	complete := true
	for _, d := range cur.Disks {
		n, still := next.DiskByName(d.Name)
		switch {
		case !still:
			if !dryRun {
				if err := m.hotRemoveDisk(ctx, mon, d.Name); err != nil {
					return false, err
				}
			}
		case n.Path != d.Path || n.ReadOnly != d.ReadOnly || n.Size < d.Size:
			complete = false
		case n.Size > d.Size:
			if !dryRun {
				if err := resizeExtraDisk(ctx, mon, d.Name, int64(n.Size)); err != nil {
					return false, fmt.Errorf("grow the disk %q: %w", d.Name, err)
				}
			}
		}
	}
	for _, d := range next.Disks {
		if _, had := cur.DiskByName(d.Name); had {
			continue
		}
		if dryRun {
			continue
		}
		ok, err := m.hotAddDisk(ctx, mon, dir, d)
		if err != nil {
			return false, err
		}
		complete = complete && ok
	}
	return complete, nil
}

// applyNICs does the same for the extra network interfaces. The interface on Spec.Network is the guest's own and
// stays: changing the network it is on waits for a restart.
func (m *Manager) applyNICs(ctx context.Context, mon qmpClient, p *proc, name string, cur, next *instance.Instance, dryRun bool) (bool, error) {
	complete := true
	for _, x := range cur.NICs {
		if !slices.ContainsFunc(next.NICs, func(n instance.NIC) bool { return n.Network == x.Network }) && !dryRun {
			if err := m.hotRemoveNIC(ctx, mon, p, name, x); err != nil {
				return false, err
			}
		}
	}
	for _, x := range next.NICs {
		k := slices.IndexFunc(cur.NICs, func(c instance.NIC) bool { return c.Network == x.Network })
		switch {
		case k >= 0 && cur.NICs[k].MAC != x.MAC:
			complete = false // its address cannot change under a running guest
		case k < 0 && !dryRun:
			ok, err := m.hotAddNIC(ctx, mon, p, name, x)
			if err != nil {
				return false, err
			}
			complete = complete && ok
		}
	}
	return complete, nil
}

type qmpClient interface {
	Execute(ctx context.Context, cmd string, args, result any) error
}

// hotAddCPUs brings the guest up to want CPUs, if the VM was started with room for them.
func hotAddCPUs(ctx context.Context, mon qmpClient, want int, dryRun bool) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	var online []struct{}
	if err := mon.Execute(cctx, "query-cpus-fast", nil, &online); err != nil {
		return false, err
	}
	need := want - len(online)
	if need <= 0 {
		return true, nil
	}
	var slots []struct {
		Type  string         `json:"type"`
		Props map[string]any `json:"props"`
		Path  string         `json:"qom-path"`
		Count int            `json:"vcpus-count"`
	}
	if err := mon.Execute(cctx, "query-hotpluggable-cpus", nil, &slots); err != nil {
		return false, err
	}
	var free []int
	for i, s := range slots {
		if s.Path == "" && s.Count == 1 {
			free = append(free, i)
		}
	}
	if len(free) < need {
		return false, nil // started without room for this many
	}
	if dryRun {
		return true, nil
	}
	for n, i := range free[:need] {
		args := map[string]any{"driver": slots[i].Type, "id": fmt.Sprintf("baryon-cpu-%d-%d", len(online)+n, time.Now().UnixNano()%1e6)}
		for k, v := range slots[i].Props {
			args[k] = v
		}
		if err := mon.Execute(cctx, "device_add", args, nil); err != nil {
			return false, err
		}
	}
	return true, nil
}

// hotAddMemory raises the guest's memory to want bytes with one DIMM, if the VM has a free slot and room below its
// ceiling. Memory comes in whole 128 MiB blocks, the unit the guest kernel adds it in.
func hotAddMemory(ctx context.Context, mon qmpClient, want int64, dryRun bool) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	var sum struct {
		Base    int64 `json:"base-memory"`
		Plugged int64 `json:"plugged-memory"`
	}
	if err := mon.Execute(cctx, "query-memory-size-summary", nil, &sum); err != nil {
		return false, err
	}
	delta := want - (sum.Base + sum.Plugged)
	if delta <= 0 {
		return true, nil
	}
	if delta%memBlock != 0 {
		return false, fmt.Errorf("%w: memory is added in blocks of 128 MiB, so %s more is not possible (use a multiple)", ErrInvalid, instance.Size(delta))
	}
	var devs []struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := mon.Execute(cctx, "query-memory-devices", nil, &devs); err != nil {
		return false, err
	}
	if dryRun {
		return len(devs) < memSlots, nil
	}
	if len(devs) >= memSlots {
		return false, nil
	}
	n := len(devs)
	for { // an id no device has
		used := false
		for _, d := range devs {
			used = used || d.Data.ID == fmt.Sprintf("baryon-dimm-%d", n)
		}
		if !used {
			break
		}
		n++
	}
	if err := mon.Execute(cctx, "object-add", map[string]any{"qom-type": "memory-backend-ram", "id": fmt.Sprintf("baryon-mem-%d", n), "size": delta}, nil); err != nil {
		if isNoRoom(err) {
			return false, nil
		}
		return false, err
	}
	if err := mon.Execute(cctx, "device_add", map[string]any{"driver": "pc-dimm", "id": fmt.Sprintf("baryon-dimm-%d", n), "memdev": fmt.Sprintf("baryon-mem-%d", n)}, nil); err != nil {
		_ = mon.Execute(cctx, "object-del", map[string]any{"id": fmt.Sprintf("baryon-mem-%d", n)}, nil)
		if isNoRoom(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// isNoRoom recognises QEMU refusing a DIMM because the ceiling or the slots are used up: not a failure, the
// restart will give the guest what it asked for.
func isNoRoom(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{"maxmem", "no free slot", "not enough free", "memory slots", "out of range"} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}
