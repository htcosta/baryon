package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

// cdromVM returns the instance if it has a CD-ROM drive: VMs do, microVMs (no IDE bus) and
// containers do not.
func (m *Manager) cdromVM(name string) (*instance.Instance, error) {
	inst, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if inst.Kind != instance.KindVM {
		return nil, fmt.Errorf("%w: %s is a %s and has no CD-ROM drive", ErrInvalid, name, inst.Kind)
	}
	return inst, nil
}

// AttachISO puts an ISO in the CD-ROM drive, in a running VM at once and in every later start until it is
// ejected. It replaces whatever was in the drive, including an install ISO. The VM boots from its disk,
// not from this: it is for drivers, rescue disks and the like.
func (m *Manager) AttachISO(ctx context.Context, name, path string) (*Info, error) {
	m.recMu.Lock()
	defer m.recMu.Unlock()
	inst, err := m.cdromVM(name)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\n\x00") {
		return nil, fmt.Errorf("%w: the ISO path must be absolute, got %q", ErrInvalid, path)
	}
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a readable file", ErrInvalid, path)
	}

	m.mu.Lock()
	p, running := m.running[name]
	m.mu.Unlock()
	if running {
		mon := p.mon.Load()
		if mon == nil {
			return nil, fmt.Errorf("%w: %s is still starting", ErrNotRunning, name)
		}
		// Empty the drive first, forcibly: the guest may have locked its tray. An already empty drive
		// makes the second step complain, which is no problem.
		if err := removeMedium(ctx, p); err != nil && !strings.Contains(err.Error(), "no medium") {
			return nil, err
		}
		if err := mon.Execute(ctx, "blockdev-change-medium", map[string]any{"id": qemu.CDROMID, "filename": path, "format": "raw"}, nil); err != nil {
			return nil, fmt.Errorf("insert the ISO: %w", err)
		}
		p.mu.Lock()
		p.isoAttached = false // an install ISO that was there is gone: a later reset must not eject this one
		p.mu.Unlock()
	}
	inst.Media, inst.ISOAttached = path, false
	if err := m.store.Save(inst); err != nil {
		return nil, err
	}
	m.cfg.Logf("%s: ISO attached: %s", name, path)
	m.publish(Event{Instance: name, Type: "iso-attached", Detail: path})
	return m.info(inst), nil
}

// EjectISO takes whatever is in the CD-ROM drive out: the install ISO or one attached later. A VM that
// is not running just stops having it at its next start.
func (m *Manager) EjectISO(ctx context.Context, name string) (*Info, error) {
	m.recMu.Lock()
	defer m.recMu.Unlock()
	inst, err := m.cdromVM(name)
	if err != nil {
		return nil, err
	}
	if inst.Media == "" && !inst.ISOAttached {
		return nil, fmt.Errorf("%w: %s has no ISO attached", ErrInvalid, name)
	}
	m.mu.Lock()
	p, running := m.running[name]
	m.mu.Unlock()
	if running && p.mon.Load() != nil {
		if err := removeMedium(ctx, p); err != nil && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "no medium") {
			return nil, err
		}
		p.mu.Lock()
		p.isoAttached = false
		p.mu.Unlock()
	}
	inst.Media, inst.ISOAttached = "", false
	if err := m.store.Save(inst); err != nil {
		return nil, err
	}
	m.cfg.Logf("%s: ISO ejected", name)
	m.publish(Event{Instance: name, Type: "iso-ejected"})
	return m.info(inst), nil
}

// uefi returns the firmware code and the VM's own variable store for a start. The store was made
// when the VM was; if it is gone it is made again from the template (the VM then forgets its boot
// entries, which UEFI rebuilds, rather than failing to start).
func (m *Manager) uefi(name, dir string, secureBoot bool) (code, vars string, err error) {
	if !m.cfg.Firmware.Usable() {
		return "", "", fmt.Errorf("start %s: it boots with UEFI, but no firmware (OVMF) was found on this host: "+
			"install it (e.g. the ovmf or edk2-ovmf package) or name the files in qemu.firmware in the configuration", name)
	}
	vars = filepath.Join(dir, "nvram.fd")
	if fi, serr := os.Stat(vars); serr != nil || !fi.Mode().IsRegular() {
		m.cfg.Logf("%s: the UEFI variable store is missing: making a fresh one", name)
		if err := fsutil.CopyFileAtomic(vars, m.varsTemplate(secureBoot), 0o600); err != nil {
			return "", "", fmt.Errorf("start %s: making the UEFI variable store: %w", name, err)
		}
	}
	return m.cfg.Firmware.Code, vars, nil
}
