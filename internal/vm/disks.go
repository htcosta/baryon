package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/qemu"
)

// diskPath is where the file of a disk baryon made lives.
func (m *Manager) diskPath(instDir, name string) string {
	return filepath.Join(instDir, "disks", name+".qcow2")
}

// ensureDisk makes sure the file behind an extra disk exists and returns what QEMU is given for it. A disk that
// has a size is a qcow2 file baryon keeps in the instance's directory: made if missing (a disk detached earlier keeps
// its data and is found again), and grown if the spec now asks for more. One with a path is attached as it is.
func (m *Manager) ensureDisk(ctx context.Context, instDir string, d instance.Disk) (qemu.Drive, error) {
	if d.Path != "" {
		format, err := m.attachedFormat(ctx, d)
		if err != nil {
			return qemu.Drive{}, err
		}
		return qemu.Drive{Name: d.Name, File: d.Path, Format: format, ReadOnly: d.ReadOnly}, nil
	}
	path := m.diskPath(instDir, d.Name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return qemu.Drive{}, err
	}
	switch info, err := m.cfg.QEMUImg.Info(ctx, path); {
	case errors.Is(err, os.ErrNotExist) || err != nil && !fileExists(path):
		if err := m.cfg.QEMUImg.Create(ctx, path, int64(d.Size)); err != nil {
			return qemu.Drive{}, fmt.Errorf("make disk %q: %w", d.Name, err)
		}
	case err != nil:
		return qemu.Drive{}, fmt.Errorf("disk %q: %w", d.Name, err)
	case info.VirtualSize < int64(d.Size):
		if err := m.cfg.QEMUImg.Resize(ctx, path, int64(d.Size)); err != nil {
			return qemu.Drive{}, fmt.Errorf("grow disk %q: %w", d.Name, err)
		}
	}
	return qemu.Drive{Name: d.Name, File: path, Format: "qcow2"}, nil
}

// attachedFormat is the format QEMU is told for a disk attached by path. It is the spec's word: raw unless the spec says
// qcow2, never what the contents claim, because the guest can write the disk and a qcow2 header it forges could name any
// file of the host as a backing file, for the root daemon to open. A disk that starts like a qcow2 image but is not
// declared one is refused with the fix, and a declared qcow2 image must be self-contained.
func (m *Manager) attachedFormat(ctx context.Context, d instance.Disk) (string, error) {
	switch d.Format {
	case "qcow2":
		info, err := m.cfg.QEMUImg.InfoAs(ctx, d.Path, "qcow2")
		if err != nil {
			return "", fmt.Errorf("disk %q: %w", d.Name, err)
		}
		if ext := info.External(); ext != "" {
			return "", fmt.Errorf("disk %q: %s has a %s: baryon does not follow files that an attached image names; "+
				"make it self-contained with: qemu-img convert -O qcow2 %s NEWFILE", d.Name, d.Path, ext, d.Path)
		}
		return "qcow2", nil
	case "", "raw":
		if d.Format == "" {
			if q, err := disk.LooksLikeQcow2(d.Path); err != nil {
				return "", fmt.Errorf("disk %q: %w", d.Name, err)
			} else if q {
				return "", fmt.Errorf("disk %q: %s starts like a qcow2 image: say so with format: qcow2 "+
					"(bn disk add --format qcow2), or format: raw if it really is a raw disk", d.Name, d.Path)
			}
		}
		return "raw", nil
	}
	return "", fmt.Errorf("disk %q: unknown format %q", d.Name, d.Format)
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// driveSpecs returns the extra disks of an instance for QEMU's command line.
func (m *Manager) driveSpecs(ctx context.Context, inst *instance.Instance, instDir string) ([]qemu.Drive, error) {
	var out []qemu.Drive
	for _, d := range inst.Disks {
		dr, err := m.ensureDisk(ctx, instDir, d)
		if err != nil {
			return nil, fmt.Errorf("start %s: %w", inst.Name, err)
		}
		out = append(out, dr)
	}
	return out, nil
}

// unplugWait is how long the guest has to let go of a device it was asked to release; tests shorten it.
var unplugWait = 30 * time.Second

// hotAddDisk plugs an extra disk into the running guest. It tries the free hot-plug slots in turn.
func (m *Manager) hotAddDisk(ctx context.Context, mon qmpClient, instDir string, d instance.Disk) (bool, error) {
	dr, err := m.ensureDisk(ctx, instDir, d)
	if err != nil {
		return false, err
	}
	node, id := qemu.NodeID(d.Name), qemu.DevID(d.Name)
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	add := map[string]any{
		"driver": dr.Format, "node-name": node, "read-only": dr.ReadOnly, "discard": "unmap",
		"file": map[string]any{"driver": "file", "filename": dr.File, "read-only": dr.ReadOnly},
	}
	if err := mon.Execute(cctx, "blockdev-add", add, nil); err != nil {
		return false, fmt.Errorf("add the disk %q: %w", d.Name, err)
	}
	var last error
	for i := 0; i < hotplugPorts; i++ {
		last = mon.Execute(cctx, "device_add", map[string]any{
			"driver": "virtio-blk-pci", "id": id, "drive": node, "serial": d.Name, "bus": qemu.HotplugPortID(i),
		}, nil)
		if last == nil {
			return true, nil
		}
	}
	_ = mon.Execute(cctx, "blockdev-del", map[string]any{"node-name": node}, nil)
	return false, fmt.Errorf("no free hot-plug slot for the disk %q (%v): it is added at the next start", d.Name, last)
}

// waitGone waits until the guest has let go of a device it was asked to release, which only it can do.
func waitGone(ctx context.Context, mon qmpClient, id string) error {
	deadline := time.Now().Add(unplugWait)
	for {
		var kids []struct {
			Name string `json:"name"`
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := mon.Execute(cctx, "qom-list", map[string]any{"path": "/machine/peripheral"}, &kids)
		cancel()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(kids, func(k struct {
			Name string `json:"name"`
		}) bool {
			return k.Name == id
		}) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the guest has not released %s after %s: it asked, and QEMU finishes the removal once the guest lets go; unmount or stop using it, then try again", id, unplugWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// hotRemoveDisk asks the guest to give a disk up and, once it has, removes it from QEMU. The data stays in the file.
func (m *Manager) hotRemoveDisk(ctx context.Context, mon qmpClient, name string) error {
	id, node := qemu.DevID(name), qemu.NodeID(name)
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	if err := mon.Execute(cctx, "device_del", map[string]any{"id": id}, nil); err != nil {
		return fmt.Errorf("detach the disk %q: %w", name, err)
	}
	if err := waitGone(ctx, mon, id); err != nil {
		return err
	}
	return mon.Execute(cctx, "blockdev-del", map[string]any{"node-name": node}, nil)
}

// hotAddNIC plugs an interface on a network into the running guest.
func (m *Manager) hotAddNIC(ctx context.Context, mon qmpClient, p *proc, name string, x instance.NIC) (bool, error) {
	nic, err := m.attachExtra(p, name, x)
	if err != nil {
		return false, err
	}
	undo := func() {
		if !nic.User {
			p.dropExtra(x.Network)
			m.detach(x.Network, name)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	backend := map[string]any{"type": "tap", "id": nic.ID, "ifname": nic.Tap, "script": "no", "downscript": "no"}
	if nic.User {
		backend = map[string]any{"type": "user", "id": nic.ID}
	}
	if err := mon.Execute(cctx, "netdev_add", backend, nil); err != nil {
		undo()
		return false, fmt.Errorf("add the interface on %q: %w", x.Network, err)
	}
	var last error
	for i := 0; i < hotplugPorts; i++ {
		last = mon.Execute(cctx, "device_add", map[string]any{
			"driver": "virtio-net-pci", "id": nic.ID, "netdev": nic.ID, "mac": x.MAC, "bus": qemu.HotplugPortID(i),
		}, nil)
		if last == nil {
			return true, nil
		}
	}
	_ = mon.Execute(cctx, "netdev_del", map[string]any{"id": nic.ID}, nil)
	undo()
	return false, fmt.Errorf("no free hot-plug slot for the interface on %q (%v): it is added at the next start", x.Network, last)
}

// hotRemoveNIC asks the guest to give an interface up, then removes it and its tap.
func (m *Manager) hotRemoveNIC(ctx context.Context, mon qmpClient, p *proc, name string, x instance.NIC) error {
	id := qemu.NICID(x.Network)
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	if err := mon.Execute(cctx, "device_del", map[string]any{"id": id}, nil); err != nil {
		return fmt.Errorf("detach the interface on %q: %w", x.Network, err)
	}
	if err := waitGone(ctx, mon, id); err != nil {
		return err
	}
	if err := mon.Execute(cctx, "netdev_del", map[string]any{"id": id}, nil); err != nil {
		return err
	}
	if x.Network != network.UserNetwork {
		p.dropExtra(x.Network)
		m.detach(x.Network, name) // removes the tap; the address stays reserved for the instance
	}
	return nil
}

// resizeExtraDisk grows an extra disk of a running guest.
func resizeExtraDisk(ctx context.Context, mon qmpClient, name string, size int64) error {
	cctx, cancel := context.WithTimeout(ctx, hotplugTimeout)
	defer cancel()
	return mon.Execute(cctx, "block_resize", map[string]any{"node-name": qemu.NodeID(name), "size": size}, nil)
}
