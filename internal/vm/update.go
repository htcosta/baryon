package vm

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/qemu"
)

// UpdateResult says what an Update changed (or, for a dry run, would change).
type UpdateResult struct {
	Info            *Info    `json:"instance"`
	Changed         []string `json:"changed"`                    // spec fields that differ, e.g. "cpus"
	Applied         []string `json:"applied,omitempty"`          // the changes already in effect in the running guest (hot-added or grown live)
	RestartRequired bool     `json:"restart_required,omitempty"` // the instance is running and a change only applies at its next start
	DryRun          bool     `json:"dry_run,omitempty"`
}

// restartFields are the changes a running guest only sees after a restart. Autostart is read by
// the daemon at its own start, and a network change is refused while running.
var restartFields = []string{"cpus", "memory", "kernel", "initrd", "cmdline", "cloud_init", "agent", "ports", "disks", "nics", "tpm"}

// Update makes the mutable parts of an instance match spec: cpus, memory, autostart, network,
// kernel, initrd, cmdline, cloud_init, agent and ports. Changes apply at the next start. What was decided
// when the instance was made (kind, image, iso) cannot change, and clone and disk are only
// compared when spec sets them. An empty network keeps the current one.
func (m *Manager) Update(ctx context.Context, name string, spec instance.Spec, dryRun bool) (*UpdateResult, error) {
	m.recMu.Lock()
	defer m.recMu.Unlock()

	cur, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	spec = spec.WithDefaults()
	if spec.Name != name {
		return nil, fmt.Errorf("%w: the spec is named %q but the instance is %q", ErrInvalid, spec.Name, name)
	}

	var frozen []string
	check := func(field string, have, want any, set bool) {
		if set && have != want {
			frozen = append(frozen, fmt.Sprintf("%s (%v -> %v)", field, have, want))
		}
	}
	check("kind", cur.Kind, spec.Kind, true)
	check("image", cur.Image, spec.Image, true)
	check("iso", cur.ISO, spec.ISO, true)
	check("clone", cur.Clone, spec.Clone, spec.Clone != "" && cur.Image != "")
	check("firmware", cur.Firmware, spec.Firmware, spec.Firmware != "")    // the installed system depends on how it boots
	check("secure_boot", cur.SecureBoot, spec.SecureBoot, spec.SecureBoot) // the variable store it started from has the keys
	check("display", cur.Display, spec.Display, spec.Display != "")        // whose QEMU it is, and whose files, was decided at creation
	if len(frozen) > 0 {
		return nil, fmt.Errorf("%w: %s cannot be changed on an existing instance: %s; delete and recreate it",
			ErrInvalid, name, strings.Join(frozen, ", "))
	}

	// A microVM that names no kernel boots its image's, from the version its disk was made from.
	if err := m.useImageKernel(&spec, cur.ImageTag); err != nil {
		return nil, err
	}

	// A bigger disk is applied; a smaller one cannot be (it would cut the guest's data off).
	diskTo, err := m.diskTarget(ctx, name, cur, spec)
	if err != nil {
		return nil, err
	}

	next := *cur
	next.CPUs, next.Memory, next.Autostart = spec.CPUs, spec.Memory, spec.Autostart
	next.MaxCPUs, next.MaxMemory = spec.MaxCPUs, spec.MaxMemory
	next.TPM = spec.TPM
	next.Disks = spec.Disks
	next.NICs = slices.Clone(spec.NICs)
	for i, n := range next.NICs { // an interface keeps its MAC; a new one gets its own
		if n.MAC != "" {
			continue
		}
		if k := slices.IndexFunc(cur.NICs, func(c instance.NIC) bool { return c.Network == n.Network }); k >= 0 && cur.NICs[k].MAC != "" {
			next.NICs[i].MAC = cur.NICs[k].MAC
		} else if next.NICs[i].MAC, err = qemu.RandomMAC(rand.Reader); err != nil {
			return nil, err
		}
	}
	next.Kernel, next.Initrd, next.Cmdline = spec.Kernel, spec.Initrd, spec.Cmdline
	next.CloudInit = spec.CloudInit
	next.Agent = spec.Agent
	next.Ports = spec.Ports
	if spec.Network != "" {
		next.Network = spec.Network
	}
	if err := next.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}

	var changed []string
	diff := func(field string, same bool) {
		if !same {
			changed = append(changed, field)
		}
	}
	diff("cpus", cur.CPUs == next.CPUs)
	diff("memory", cur.Memory == next.Memory)
	diff("autostart", cur.Autostart == next.Autostart)
	diff("network", cur.Network == next.Network)
	diff("kernel", cur.Kernel == next.Kernel)
	diff("initrd", cur.Initrd == next.Initrd)
	diff("cmdline", cur.Cmdline == next.Cmdline)
	diff("cloud_init", sameCloudInit(cur.CloudInit, next.CloudInit))
	diff("agent", cur.Agent == next.Agent)
	diff("tpm", cur.TPM == next.TPM)
	diff("disks", slices.Equal(cur.Disks, next.Disks))
	diff("nics", slices.Equal(cur.NICs, next.NICs))
	diff("max_cpus", cur.MaxCPUs == next.MaxCPUs)
	diff("max_memory", cur.MaxMemory == next.MaxMemory)
	if diskTo > 0 {
		changed = append(changed, "disk")
		next.Disk = instance.Size(diskTo)
	}
	diff("ports", slices.Equal(cur.Ports, next.Ports))

	for field, p := range map[string]string{"kernel": next.Kernel, "initrd": next.Initrd} {
		if p != "" && slices.Contains(changed, field) {
			if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
				return nil, fmt.Errorf("%w: %s %q is not a readable file", ErrInvalid, field, p)
			}
		}
	}

	m.mu.Lock()
	_, running := m.running[name]
	m.mu.Unlock()
	if slices.Contains(changed, "network") {
		if running {
			return nil, fmt.Errorf("%w: %s must be stopped to change its network", ErrRunning, name)
		}
		if next.Network != network.UserNetwork && (m.cfg.Networks == nil || !m.cfg.Networks.Has(next.Network)) {
			return nil, fmt.Errorf("%w: network %q is not configured (use %q for QEMU's built-in networking)", ErrInvalid, next.Network, network.UserNetwork)
		}
	}

	res := &UpdateResult{Changed: changed, DryRun: dryRun}
	// What can be done to a guest that is running, is: bigger disk, more CPUs, more memory. The rest waits for a restart.
	applied, err := m.applyLive(ctx, name, cur, &next, diskTo, dryRun)
	if err != nil {
		if !dryRun && len(applied) > 0 {
			// The steps are made one after the other on the running guest: the ones before the failure are in effect. The record
			// must say so, or it would show less than the guest has (and the next change of the same kind would start from there).
			if saveErr := m.store.Save(recordOfWhatWasApplied(cur, &next, applied)); saveErr != nil {
				m.cfg.Logf("%s: recording what was applied before the failure: %v", name, saveErr)
			}
			err = fmt.Errorf("%w (already applied to the running guest, and kept: %s)", err, strings.Join(applied, ", "))
		}
		return nil, err
	}
	res.Applied = applied
	for _, f := range restartFields {
		res.RestartRequired = res.RestartRequired || (running && slices.Contains(changed, f) && !slices.Contains(applied, f))
	}
	if diskTo > 0 && !dryRun && !running { // stopped: the file is grown now
		if err := m.growDisk(ctx, name, nil, diskTo); err != nil {
			return nil, err
		}
		res.Applied = append(res.Applied, "disk")
	}
	if dryRun || len(changed) == 0 {
		res.Info = m.info(&next)
		return res, nil
	}

	if err := m.store.Save(&next); err != nil {
		return nil, err
	}
	if slices.Contains(changed, "network") && m.cfg.Networks != nil && cur.Network != "" && cur.Network != network.UserNetwork {
		m.cfg.Networks.Release(cur.Network, name) // the new network hands out its own address at start
	}
	if m.cfg.Networks != nil { // an interface that is gone gives its address back
		for _, n := range nicNetworks(cur) {
			if n != network.UserNetwork && !slices.Contains(nicNetworks(&next), n) {
				m.cfg.Networks.Release(n, name)
			}
		}
	}
	if running {
		m.notePending(name, changed, res.Applied)
	}
	m.cfg.Logf("%s: updated (%s)", name, strings.Join(changed, ", "))
	m.publish(Event{Instance: name, Type: "updated", Detail: strings.Join(changed, ", ")})
	res.Info = m.info(&next)
	return res, nil
}

// notePending remembers which changes a running guest has not got yet, for `bn info`, and keeps them with its other
// run state so a daemon that takes the guest over knows too.
func (m *Manager) notePending(name string, changed, applied []string) {
	var waiting []string
	for _, f := range restartFields {
		if slices.Contains(changed, f) && !slices.Contains(applied, f) {
			waiting = append(waiting, f)
		}
	}
	m.mu.Lock()
	p := m.running[name]
	m.mu.Unlock()
	if p == nil || len(waiting) == 0 {
		return
	}
	all := p.addPending(waiting)
	if err := writeRunState(m.runtimeDir(name), runState{CID: p.cid, TPMPID: p.tpmPID, Pending: all}); err != nil {
		m.cfg.Logf("%s: recording what waits for a restart: %v", name, err)
	}
}

func sameCloudInit(a, b *instance.CloudInit) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UserData == b.UserData && a.NetworkConfig == b.NetworkConfig && slices.Equal(a.SSHKeys, b.SSHKeys)
}

// recordOfWhatWasApplied is the record as it stands when only the applied fields of next are in effect on the guest.
func recordOfWhatWasApplied(cur, next *instance.Instance, applied []string) *instance.Instance {
	part := *cur
	for _, f := range applied {
		switch f {
		case "cpus":
			part.CPUs = next.CPUs
		case "memory":
			part.Memory = next.Memory
		case "disk":
			part.Disk = next.Disk
		case "disks":
			part.Disks = next.Disks
		case "nics":
			part.NICs = next.NICs
		}
	}
	return &part
}
