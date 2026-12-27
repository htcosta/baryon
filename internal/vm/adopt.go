package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
)

const (
	runStateFile = "run.json"
	watchEvery   = 500 * time.Millisecond
)

// runState is what a running instance needs to be taken over by another daemon and that is not in its
// record or on the QEMU command line.
type runState struct {
	CID    uint32 `json:"cid,omitempty"`     // vsock context id
	TPMPID int    `json:"tpm_pid,omitempty"` // the swtpm of the instance, stopped with it
	// Pending are changes made while it runs that only apply at its next start, so `bn info` can say so after
	// the daemon that was told about them is gone.
	Pending []string `json:"pending,omitempty"`
}

func writeRunState(runDir string, st runState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(runDir, runStateFile), b, 0o640)
}

func readRunState(runDir string) runState {
	var st runState
	if b, err := os.ReadFile(filepath.Join(runDir, runStateFile)); err == nil {
		_ = json.Unmarshal(b, &st) // a missing or damaged file means defaults: the instance is still adopted
	}
	return st
}

func (m *Manager) isRunning(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.running[name]
	return ok
}

// Adopt takes over the QEMU processes that an earlier daemon started and that are still running: after
// that daemon crashed, or exited on purpose with its guests left running (see Release). They are
// recognised by the pid file in the runtime directory and the name QEMU was started with, and they
// are managed like any other: stop, console, exec, events. It returns the names it adopted.
//
// What cannot be recovered is the console history (the new daemon only sees output from now on) and how
// a process ends: it is not this daemon's child, so there is no exit status to tell a crash from a
// shutdown, and the event just says it exited.
func (m *Manager) Adopt(ctx context.Context) []string {
	all, err := m.store.List()
	if err != nil {
		m.cfg.Logf("adopt: %v", err)
	}
	var adopted []string
	for _, inst := range all {
		if inst.Kind == instance.KindContainer || m.isRunning(inst.Name) {
			continue
		}
		if err := m.adopt(ctx, inst); err != nil {
			if err != errNothingToAdopt {
				m.cfg.Logf("%s: still running from an earlier daemon but cannot be taken over: %v", inst.Name, err)
			}
			continue
		}
		adopted = append(adopted, inst.Name)
	}
	return adopted
}

var errNothingToAdopt = fmt.Errorf("no process")

func (m *Manager) adopt(ctx context.Context, inst *instance.Instance) error {
	name := inst.Name
	runDir := m.runtimeDir(name)
	dir, _ := m.store.Dir(name)
	pid, ok := strayProcess(runDir, name)
	if !ok {
		return errNothingToAdopt
	}
	st := readRunState(runDir)
	p := &proc{
		name: name, cid: st.CID, tpmPID: st.TPMPID, adopted: true, adoptPID: pid, pending: st.Pending,
		done: make(chan struct{}), exited: make(chan struct{}), eventsDone: make(chan struct{}), isoAttached: inst.ISOAttached,
	}
	if inst.Network != "" && inst.Network != network.UserNetwork {
		p.network = inst.Network
	}
	for _, x := range inst.NICs {
		if x.Network != network.UserNetwork {
			p.addExtra(x.Network)
		}
	}
	// The previous daemon's listeners went away with it; open this one's. Failing to is not a reason to
	// leave the guest unmanaged: it is reported, and the guest runs without its published ports.
	if ports := inst.PortMaps(); len(ports) > 0 && p.network != "" && m.cfg.Networks != nil {
		if a, ok := m.cfg.Networks.Addr(inst.Network, name); ok {
			var ferr error
			if p.fwd, ferr = m.startForwarder(name, inst.Network, ports, a); ferr != nil {
				m.cfg.Logf("%s: %v (its ports are not published)", name, ferr)
				p.fwd = nil
			}
		}
	}
	m.mu.Lock()
	if _, ok := m.running[name]; ok {
		m.mu.Unlock()
		p.fwd.Close()
		return nil
	}
	m.running[name] = p
	m.mu.Unlock()

	go func() {
		for processAlive(pid, name) {
			time.Sleep(watchEvery)
		}
		close(p.done)
		m.onExit(p, dir, runDir, nil)
		close(p.exited)
	}()

	mon, err := m.connect(ctx, p, filepath.Join(runDir, "qmp.sock"))
	if err != nil {
		// Leave the process alone: it is not ours to kill if all that is wrong is its monitor.
		p.released.Store(true)
		m.mu.Lock()
		delete(m.running, name)
		m.mu.Unlock()
		p.fwd.Close()
		return fmt.Errorf("connect to its monitor: %w", err)
	}
	p.mon.Store(mon)
	go m.followEvents(p)
	lg := m.openConsoleLog(name, dir)
	lg.Mark("console reattached by a new daemon: what the guest printed while none was attached is not here")
	if c, err := openConsole(filepath.Join(runDir, "serial.sock"), lg); err != nil {
		lg.Close()
		m.cfg.Logf("%s: %v (it runs, but has no console)", name, err)
	} else {
		p.console.Store(c)
	}
	m.cfg.Logf("%s: adopted a running QEMU (pid %d)", name, pid)
	m.publish(Event{Instance: name, Type: "adopted", Detail: fmt.Sprintf("pid %d", pid)})
	return nil
}

// processAlive reports whether pid is still the QEMU of the instance called name: it exists, is not a
// zombie, and was started with that name (so a reused pid is not mistaken for it).
func processAlive(pid int, name string) bool {
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || !bytes.Contains(cmdline, []byte(name+",process=baryon-"+name)) {
		return false
	}
	if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// "pid (comm) S ...": the state follows the last closing parenthesis.
		if i := strings.LastIndexByte(string(stat), ')'); i >= 0 && i+2 < len(stat) && stat[i+2] == 'Z' {
			return false
		}
	}
	return true
}

// Release lets go of every running instance without stopping it, for a daemon that exits while its
// guests keep running. Their monitor and console connections are closed so a daemon that starts later can
// open its own (QEMU allows one of each), and nothing more is touched: the processes, the runtime
// directories and the host side of their networks stay as they are for Adopt.
func (m *Manager) Release() {
	m.mu.Lock()
	procs := make([]*proc, 0, len(m.running))
	for _, p := range m.running {
		procs = append(procs, p)
	}
	m.running = map[string]*proc{}
	m.mu.Unlock()
	for _, p := range procs {
		p.released.Store(true)
		p.silent.Store(true)
		p.fwd.Close()
		if c := p.console.Load(); c != nil {
			c.end(ErrConsoleClosed)
		}
		if mon := p.mon.Load(); mon != nil {
			mon.Close()
		}
	}
}
