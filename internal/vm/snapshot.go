package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
	"github.com/htcosta/baryon/internal/qmp"
)

// Snapshot is a point an instance can go back to. The data lives inside the instance's qcow2 disks (internal
// snapshots); this record says which disks it covers and whether it holds the guest's memory too.
type Snapshot struct {
	Name    string    `yaml:"name" json:"name"`
	Created time.Time `yaml:"created" json:"created"`
	// Memory is true for a snapshot of a running guest: RAM and device state are in it, so restoring resumes the guest
	// exactly where it was. Without it (a stopped instance) it is the disks only: restoring boots from them.
	Memory  bool     `yaml:"memory,omitempty" json:"memory,omitempty"`
	Disks   []string `yaml:"disks" json:"disks"` // "disk0" for the system disk, then the extra disks by name
	Comment string   `yaml:"comment,omitempty" json:"comment,omitempty"`
}

var snapNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,39}$`)

const (
	snapshotsFile   = "snapshots.yaml"
	systemDiskName  = "disk0"
	snapshotJobWait = 10 * time.Minute // saving the memory of a big guest takes a while
)

var snapMu sync.Mutex // serialises changes to every instance's snapshot list; they are rare

func (m *Manager) readSnapshots(dir string) ([]Snapshot, error) {
	b, err := os.ReadFile(filepath.Join(dir, snapshotsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	if err := yaml.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", snapshotsFile, err)
	}
	return out, nil
}

func (m *Manager) writeSnapshots(dir string, list []Snapshot) error {
	b, err := yaml.Marshal(list)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, snapshotsFile), b, 0o600)
}

// Snapshots lists an instance's snapshots, oldest first.
func (m *Manager) Snapshots(name string) ([]Snapshot, error) {
	if m.isContainer(name) {
		return nil, fmt.Errorf("%w: %s is a container, which has no snapshots", ErrInvalid, name)
	}
	dir, err := m.store.Dir(name)
	if err != nil {
		return nil, err
	}
	if _, err := m.store.Get(name); err != nil {
		return nil, err
	}
	snapMu.Lock()
	defer snapMu.Unlock()
	return m.readSnapshots(dir)
}

func (m *Manager) isContainer(name string) bool {
	inst, err := m.store.Get(name)
	return err == nil && inst.Kind == instance.KindContainer
}

// snapshotDisks returns the disks a snapshot covers: file and block node of each. A disk that is not a qcow2
// image cannot hold a snapshot and is an error naming it.
func (m *Manager) snapshotDisks(ctx context.Context, inst *instance.Instance, dir string) (names, files, nodes []string, err error) {
	names, files, nodes = []string{systemDiskName}, []string{filepath.Join(dir, "disk.qcow2")}, []string{qemu.SystemNode}
	for _, d := range inst.Disks {
		dr, derr := m.ensureDisk(ctx, dir, d)
		if derr != nil {
			return nil, nil, nil, derr
		}
		if dr.Format != "qcow2" {
			return nil, nil, nil, fmt.Errorf("%w: the disk %q is a raw image or device, which cannot hold a snapshot: detach it first (bn disk rm)", ErrInvalid, d.Name)
		}
		names, files, nodes = append(names, d.Name), append(files, dr.File), append(nodes, qemu.NodeID(d.Name))
	}
	return names, files, nodes, nil
}

// SnapshotCreate takes a snapshot of an instance. A running one is saved with its memory and devices without
// stopping (the guest pauses for the time it takes to write them); a stopped one by snapshotting its disks.
func (m *Manager) SnapshotCreate(ctx context.Context, name, snap, comment string) (*Snapshot, error) {
	if !snapNameRe.MatchString(snap) {
		return nil, fmt.Errorf("%w: snapshot name %q must match %s", ErrInvalid, snap, snapNameRe)
	}
	inst, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if inst.Kind == instance.KindContainer {
		return nil, fmt.Errorf("%w: %s is a container, which has no snapshots", ErrInvalid, name)
	}
	dir, _ := m.store.Dir(name)
	snapMu.Lock()
	defer snapMu.Unlock()
	list, err := m.readSnapshots(dir)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(list, func(s Snapshot) bool { return s.Name == snap }) {
		return nil, fmt.Errorf("%w: %s already has a snapshot called %q", instance.ErrExists, name, snap)
	}
	names, files, nodes, err := m.snapshotDisks(ctx, inst, dir)
	if err != nil {
		return nil, err
	}
	rec := Snapshot{Name: snap, Created: time.Now().UTC().Truncate(time.Second), Disks: names, Comment: comment}

	m.mu.Lock()
	p := m.running[name]
	m.mu.Unlock()
	if p != nil && p.mon.Load() != nil {
		rec.Memory = true
		if err := runJob(ctx, p.mon.Load(), "snapshot-save", map[string]any{"tag": snap, "vmstate": qemu.SystemNode, "devices": nodes}); err != nil {
			return nil, fmt.Errorf("snapshot %s of %s: %w", snap, name, err)
		}
	} else {
		var done []string
		for i, f := range files {
			if err := m.cfg.QEMUImg.SnapshotCreate(ctx, f, snap); err != nil {
				for _, d := range done { // all of the disks or none
					_ = m.cfg.QEMUImg.SnapshotDelete(ctx, d, snap)
				}
				return nil, fmt.Errorf("snapshot of the disk %q: %w", names[i], err)
			}
			done = append(done, f)
		}
	}
	if err := m.writeSnapshots(dir, append(list, rec)); err != nil {
		return nil, err
	}
	m.cfg.Logf("%s: snapshot %s (%s)", name, snap, map[bool]string{true: "with memory", false: "disks"}[rec.Memory])
	m.publish(Event{Instance: name, Type: "snapshot", Detail: snap})
	return &rec, nil
}

// SnapshotRestore takes an instance back to a snapshot. One with memory, restored while the instance runs or is
// stopped, resumes the guest where it was (a stopped instance is started, paused, loaded, and let go); diskOnly
// ignores the memory and needs the instance stopped, and boots from the saved disks.
func (m *Manager) SnapshotRestore(ctx context.Context, name, snap string, diskOnly bool) error {
	inst, err := m.store.Get(name)
	if err != nil {
		return err
	}
	if inst.Kind == instance.KindContainer {
		return fmt.Errorf("%w: %s is a container, which has no snapshots", ErrInvalid, name)
	}
	dir, _ := m.store.Dir(name)
	snapMu.Lock()
	list, err := m.readSnapshots(dir)
	snapMu.Unlock()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(s Snapshot) bool { return s.Name == snap })
	if i < 0 {
		return fmt.Errorf("%w: %s has no snapshot called %q", instance.ErrNotFound, name, snap)
	}
	rec := list[i]
	p, mon, err := m.liveMonitor(name)
	if err != nil {
		return err
	}
	running := p != nil

	if rec.Memory && !diskOnly {
		_, _, nodes, err := m.snapshotDisks(ctx, inst, dir)
		if err != nil {
			return err
		}
		if !slices.Equal(rec.Disks, snapshotDiskNames(inst)) {
			return fmt.Errorf("%w: the disks of %s changed since %q was taken (%v then, %v now): a snapshot with memory needs the same hardware; "+
				"restore its disks only (--disk-only) or put the disks back", ErrInvalid, name, snap, rec.Disks, snapshotDiskNames(inst))
		}
		if running {
			if err := runJob(ctx, mon, "snapshot-load", map[string]any{"tag": snap, "vmstate": qemu.SystemNode, "devices": nodes}); err != nil {
				return fmt.Errorf("restore %s of %s: %w", snap, name, err)
			}
			return mon.Execute(ctx, "cont", nil, nil)
		}
		return m.start(ctx, name, &loadSnapshot{tag: snap, nodes: nodes})
	}
	if running {
		return fmt.Errorf("%w: %s is running: stop it to restore the disks of %q, or restore the snapshot with its memory", ErrRunning, name, snap)
	}
	for _, d := range rec.Disks {
		f, ok := m.snapshotFile(dir, inst, d)
		if !ok {
			continue // that disk is gone, and with it what it held
		}
		if err := m.cfg.QEMUImg.SnapshotApply(ctx, f, snap); err != nil {
			return fmt.Errorf("restore the disk %q: %w", d, err)
		}
	}
	m.cfg.Logf("%s: restored snapshot %s (disks)", name, snap)
	m.publish(Event{Instance: name, Type: "restored", Detail: snap})
	return nil
}

// snapshotFile finds the file of a disk named in a snapshot: the system disk, an extra disk the instance has now, or
// one it had that baryon kept the file of.
func (m *Manager) snapshotFile(dir string, inst *instance.Instance, name string) (string, bool) {
	f := filepath.Join(dir, "disk.qcow2")
	if name != systemDiskName {
		f = m.diskPath(dir, name)
		if d, ok := inst.DiskByName(name); ok && d.Path != "" {
			f = d.Path
		}
	}
	_, err := os.Stat(f)
	return f, err == nil
}

func snapshotDiskNames(inst *instance.Instance) []string {
	out := []string{systemDiskName}
	for _, d := range inst.Disks {
		out = append(out, d.Name)
	}
	return out
}

// SnapshotDelete removes a snapshot from every disk that holds it.
func (m *Manager) SnapshotDelete(ctx context.Context, name, snap string) error {
	inst, err := m.store.Get(name)
	if err != nil {
		return err
	}
	if inst.Kind == instance.KindContainer {
		return fmt.Errorf("%w: %s is a container, which has no snapshots", ErrInvalid, name)
	}
	dir, _ := m.store.Dir(name)
	snapMu.Lock()
	defer snapMu.Unlock()
	list, err := m.readSnapshots(dir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(s Snapshot) bool { return s.Name == snap })
	if i < 0 {
		return fmt.Errorf("%w: %s has no snapshot called %q", instance.ErrNotFound, name, snap)
	}
	rec := list[i]
	m.mu.Lock()
	p := m.running[name]
	m.mu.Unlock()
	if p != nil && p.mon.Load() != nil {
		_, _, nodes, err := m.snapshotDisks(ctx, inst, dir)
		if err != nil {
			return err
		}
		if err := runJob(ctx, p.mon.Load(), "snapshot-delete", map[string]any{"tag": snap, "devices": nodes}); err != nil {
			return fmt.Errorf("delete snapshot %s of %s: %w", snap, name, err)
		}
	} else {
		for _, d := range rec.Disks {
			f, ok := m.snapshotFile(dir, inst, d)
			if !ok {
				continue // the disk is gone: so is what it held
			}
			tags, err := m.cfg.QEMUImg.SnapshotTags(ctx, f)
			if err != nil {
				return err
			}
			if slices.Contains(tags, snap) {
				if err := m.cfg.QEMUImg.SnapshotDelete(ctx, f, snap); err != nil {
					return fmt.Errorf("delete the snapshot from the disk %q: %w", d, err)
				}
			}
		}
	}
	if err := m.writeSnapshots(dir, slices.Delete(list, i, i+1)); err != nil {
		return err
	}
	m.publish(Event{Instance: name, Type: "snapshot-deleted", Detail: snap})
	return nil
}

// runJob starts one of QEMU's block-job style commands (snapshot-save, -load and -delete are jobs) and waits for it
// to finish, returning the error it concluded with.
func runJob(ctx context.Context, mon qmpClient, cmd string, args map[string]any) error {
	id := fmt.Sprintf("baryon-%s-%d", cmd, time.Now().UnixNano())
	a := map[string]any{"job-id": id}
	for k, v := range args {
		a[k] = v
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotJobWait)
	defer cancel()
	if err := mon.Execute(ctx, cmd, a, nil); err != nil {
		return err
	}
	for {
		var jobs []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := mon.Execute(ctx, "query-jobs", nil, &jobs); err != nil {
			return err
		}
		for _, j := range jobs {
			if j.ID != id || j.Status != "concluded" {
				continue
			}
			_ = mon.Execute(ctx, "job-dismiss", map[string]any{"id": id}, nil)
			if j.Error != "" {
				return errors.New(j.Error)
			}
			return nil
		}
		if !slices.ContainsFunc(jobs, func(j struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}) bool {
			return j.ID == id
		}) {
			return nil // already gone: finished and dismissed
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// liveMonitor returns the running process of name and its monitor. Neither is there when the instance is not running. An
// instance that is starting has a process but no monitor yet, and is refused: using the nil monitor would be a crash.
func (m *Manager) liveMonitor(name string) (*proc, *qmp.Client, error) {
	m.mu.Lock()
	p := m.running[name]
	m.mu.Unlock()
	if p == nil {
		return nil, nil, nil
	}
	mon := p.mon.Load()
	if mon == nil {
		return nil, nil, fmt.Errorf("%w: %s is still starting: try again in a moment", ErrInvalid, name)
	}
	return p, mon, nil
}
