package vm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
)

// Stat is a reading of what one instance uses. The counters (CPU time, disk and network bytes) only ever
// grow while the instance runs; a rate is the difference between two readings over the time between them, so
// the daemon keeps no state and any number of clients can ask.
type Stat struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	State    State  `json:"state"`
	CPUs     int    `json:"cpus,omitempty"`      // as configured
	CPUNanos uint64 `json:"cpu_ns,omitempty"`    // cumulative CPU time
	MemBytes uint64 `json:"mem_bytes,omitempty"` // a VM: resident on the host (the guest's own accounting is not visible); a container: in use
	MemLimit uint64 `json:"mem_limit,omitempty"` // configured memory; 0 is unlimited
	// DiskRead and DiskWrite are bytes through the instance's disks; NetRx and NetTx are bytes as the guest sees
	// them (received by the guest). NetKnown is false when the host cannot count them (QEMU's user-mode network).
	DiskRead  uint64    `json:"disk_read,omitempty"`
	DiskWrite uint64    `json:"disk_write,omitempty"`
	NetRx     uint64    `json:"net_rx,omitempty"`
	NetTx     uint64    `json:"net_tx,omitempty"`
	NetKnown  bool      `json:"net_known,omitempty"`
	IP        string    `json:"ip,omitempty"`
	At        time.Time `json:"at"`
}

const (
	clockTicks   = 100 // USER_HZ: the unit of /proc/PID/stat's times, 100 on every Linux architecture baryon runs on
	statsTimeout = 2 * time.Second
	sysClassNet  = "/sys/class/net"
)

// Stats returns a reading for every VM and microVM, running or not.
func (m *Manager) Stats(ctx context.Context) ([]Stat, error) {
	all, err := m.store.List()
	out := make([]Stat, 0, len(all))
	for _, inst := range all {
		if inst.Kind == instance.KindContainer {
			continue
		}
		out = append(out, m.statOf(ctx, inst))
	}
	return out, err
}

func (m *Manager) statOf(ctx context.Context, inst *instance.Instance) Stat {
	info := m.info(inst)
	s := Stat{Name: inst.Name, Kind: string(inst.Kind), State: info.State, CPUs: inst.CPUs, MemLimit: uint64(inst.Memory), IP: info.IP, At: time.Now().UTC()}
	if info.State != StateRunning || info.PID <= 0 {
		return s
	}
	if cpu, rss, err := readProc("/proc", info.PID); err == nil {
		s.CPUNanos, s.MemBytes = cpu, rss
	}
	m.mu.Lock()
	p := m.running[inst.Name]
	m.mu.Unlock()
	if p != nil {
		if mon := p.mon.Load(); mon != nil {
			cctx, cancel := context.WithTimeout(ctx, statsTimeout)
			var devs []struct {
				Stats struct {
					Read  uint64 `json:"rd_bytes"`
					Write uint64 `json:"wr_bytes"`
				} `json:"stats"`
			}
			if err := mon.Execute(cctx, "query-blockstats", nil, &devs); err == nil {
				for _, d := range devs {
					s.DiskRead += d.Stats.Read
					s.DiskWrite += d.Stats.Write
				}
			}
			cancel()
		}
	}
	if inst.Network != "" && inst.Network != network.UserNetwork {
		// The tap is the guest's cable: what it transmits is what the guest receives.
		tap := network.TapName(inst.Network, inst.Name)
		rx, err1 := readCounter(filepath.Join(sysClassNet, tap, "statistics", "tx_bytes"))
		tx, err2 := readCounter(filepath.Join(sysClassNet, tap, "statistics", "rx_bytes"))
		if err1 == nil && err2 == nil {
			s.NetRx, s.NetTx, s.NetKnown = rx, tx, true
		}
	}
	return s
}

// readProc returns the CPU time (user and system) in nanoseconds and the resident set in bytes of a process.
func readProc(root string, pid int) (cpuNanos, rssBytes uint64, err error) {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", root, pid))
	if err != nil {
		return 0, 0, err
	}
	// "pid (comm) S ppid ..." with comm possibly holding spaces and parentheses: fields count from after the last ')'.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, 0, fmt.Errorf("unreadable %s/%d/stat", root, pid)
	}
	f := strings.Fields(s[i+1:])
	// f[0] is the state (field 3 of the file), so utime (14) is f[11], stime (15) is f[12], rss in pages (24) is f[21].
	if len(f) < 22 {
		return 0, 0, fmt.Errorf("short %s/%d/stat", root, pid)
	}
	ut, err1 := strconv.ParseUint(f[11], 10, 64)
	st, err2 := strconv.ParseUint(f[12], 10, 64)
	pages, err3 := strconv.ParseUint(f[21], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, fmt.Errorf("bad numbers in %s/%d/stat", root, pid)
	}
	return (ut + st) * (1_000_000_000 / clockTicks), pages * uint64(os.Getpagesize()), nil
}

func readCounter(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}
