package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/htcosta/bunk/internal/cloudinit"
	"github.com/htcosta/bunk/internal/fsutil"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/iso9660"
	"github.com/htcosta/bunk/internal/network"
	"github.com/htcosta/bunk/internal/portfwd"
	"github.com/htcosta/bunk/internal/qemu"
	"github.com/htcosta/bunk/internal/qmp"
)

const (
	qmpConnectTimeout = 15 * time.Second
	ejectTimeout      = 10 * time.Second
	agentDialTimeout  = 5 * time.Second
	agentRetryEvery   = 500 * time.Millisecond
	logTailBytes      = 1500
)

// proc is one running QEMU process.
type proc struct {
	name    string
	cid     uint32 // vsock context id of an instance with an agent, else 0; set before QEMU starts, then read-only
	network string // bunk network whose tap must be removed when the process is gone; set before QEMU starts, then read-only
	cmd     *exec.Cmd
	pidv    atomic.Int32               // the pid of the QEMU this daemon started, set once it is running; read by Stop from another goroutine
	mon     atomic.Pointer[qmp.Client] // set once QEMU's monitor is connected
	console atomic.Pointer[console]    // set once the serial console is connected

	extra    []string           // bunk networks of the extra interfaces, whose taps go with the process; guarded by mu
	fwd      *portfwd.Forwarder // published ports of an instance on a bunk network; set before the process or its watcher starts, then read-only
	tpmPID   int                // the instance's swtpm, if it has one; killed when the process is gone
	adopted  bool               // a QEMU a previous daemon started: not our child, so no exit status and no Wait
	adoptPID int                // its pid
	released atomic.Bool        // this daemon let go of it (Release) and must not touch its runtime directory any more

	startDone  chan struct{} // closed when Start has returned, launched or not; nil for a process taken over from an earlier daemon
	done       chan struct{} // closed when the process has exited
	exited     chan struct{} // closed when the exit has been fully processed (state and runtime dir cleaned up)
	eventsDone chan struct{} // closed when the QMP event stream has been fully handled
	stopping   atomic.Bool   // a stop was requested
	silent     atomic.Bool   // true until Start has succeeded: a failed start is reported by its error, not by events

	mu          sync.Mutex
	isoAttached bool
	pending     []string // changes to the record that the running guest only gets at its next start; guarded by mu
}

// pendingList is the changes waiting for a restart.
func (p *proc) pendingList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pending)
}

// addPending notes more changes waiting for a restart, and returns all of them.
func (p *proc) addPending(fields []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, f := range fields {
		if !slices.Contains(p.pending, f) {
			p.pending = append(p.pending, f)
		}
	}
	return slices.Clone(p.pending)
}

func (p *proc) pid() int {
	if p.adopted {
		return p.adoptPID
	}
	return int(p.pidv.Load())
}

func (p *proc) addExtra(n string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Contains(p.extra, n) {
		p.extra = append(p.extra, n)
	}
}

func (p *proc) dropExtra(n string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.extra = slices.DeleteFunc(p.extra, func(x string) bool { return x == n })
}

func (p *proc) extraNets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.extra)
}

// kill sends SIGKILL to QEMU, unless this daemon has already reaped it: its pid may belong to another process by then.
func (p *proc) kill() {
	select {
	case <-p.done:
		return
	default:
	}
	if pid := p.pid(); pid > 0 {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

func (m *Manager) runtimeDir(name string) string {
	return filepath.Join(m.cfg.RuntimeDir, "instances", name)
}

// Start boots an instance. It returns once QEMU is up and its monitor is connected.
func (m *Manager) Start(ctx context.Context, name string) error { return m.start(ctx, name, nil) }

// loadSnapshot makes a start resume from a snapshot taken with the guest's memory: QEMU starts paused, loads it,
// and only then lets the guest run.
type loadSnapshot struct {
	tag   string
	nodes []string
}

func (m *Manager) start(ctx context.Context, name string, load *loadSnapshot) error {
	inst, err := m.store.Get(name)
	if err != nil {
		return err
	}
	if inst.Kind == instance.KindContainer {
		return fmt.Errorf("%w: %s is a container, not a VM", ErrInvalid, name)
	}
	dir, _ := m.store.Dir(name)
	runDir := m.runtimeDir(name)

	p := &proc{name: name, startDone: make(chan struct{}), done: make(chan struct{}), exited: make(chan struct{}), eventsDone: make(chan struct{}), isoAttached: inst.ISOAttached}
	p.silent.Store(true)
	defer close(p.startDone) // registered first, so it runs after the cleanup below: Stop waits for the name to be free again
	m.mu.Lock()
	if _, ok := m.running[name]; ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrRunning, name)
	}
	if m.deleting[name] {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s is being deleted", ErrInvalid, name)
	}
	if inst.Agent {
		p.cid = m.freeCID()
	}
	m.running[name] = p // reserve the name (and the context id) so a concurrent Start cannot also launch QEMU
	m.mu.Unlock()
	started := false
	defer func() {
		if !started {
			m.mu.Lock()
			delete(m.running, name)
			m.mu.Unlock()
			m.detach(p.network, name)
			for _, n := range p.extraNets() {
				m.detach(n, name)
			}
			p.fwd.Close()
			stopTPM(p.tpmPID, dir)
		}
	}()

	if pid, ok := strayProcess(runDir, name); ok {
		return fmt.Errorf("a QEMU process (pid %d) for %s is already running outside of this daemon", pid, name)
	}
	if err := os.RemoveAll(runDir); err != nil {
		return err
	}
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		return err
	}

	agentBin := ""
	if inst.Agent {
		if agentBin, err = m.checkAgent(inst.Name); err != nil {
			return err
		}
	}
	nic, addr, err := m.attach(p, inst)
	if err != nil {
		return err
	}
	if err := m.publishPorts(p, inst, &nic, addr); err != nil {
		return err
	}
	nics := []qemu.NIC{nic}
	for _, x := range inst.NICs {
		xn, err := m.attachExtra(p, inst.Name, x)
		if err != nil {
			return err
		}
		nics = append(nics, xn)
	}
	drives, err := m.driveSpecs(ctx, inst, dir)
	if err != nil {
		return err
	}
	tpmSock := ""
	if inst.TPM {
		if p.tpmPID, tpmSock, err = m.startTPM(name, dir, runDir); err != nil {
			return err
		}
	}
	if err := writeRunState(runDir, runState{CID: p.cid, TPMPID: p.tpmPID}); err != nil {
		return err
	}

	spec := qemu.Spec{
		Name: name, MicroVM: inst.Kind == "microvm", Accel: m.cfg.Accel,
		CPUs: inst.CPUs, MemoryMiB: inst.Memory.MiB(),
		Disk:   filepath.Join(dir, "disk.qcow2"),
		Kernel: inst.Kernel, Initrd: inst.Initrd, Cmdline: inst.Cmdline,
		NICs:         nics,
		Drives:       drives,
		QMPSocket:    filepath.Join(runDir, "qmp.sock"),
		SerialSocket: filepath.Join(runDir, "serial.sock"),
		PIDFile:      filepath.Join(runDir, "pid"),
	}
	spec.FirmwareSMM = inst.Firmware == instance.FirmwareUEFI && m.cfg.Firmware.SMM()
	spec.MaxCPUs, spec.MaxMemoryMiB, spec.MemSlots, spec.HotplugPorts = headroom(inst, spec.FirmwareSMM)
	switch {
	case inst.ISOAttached:
		spec.ISO, spec.BootCD = inst.ISO, true
	case inst.Media != "":
		spec.ISO = inst.Media
	}
	spec.TPMSocket = tpmSock
	spec.Paused = load != nil
	if inst.VNC {
		spec.VNCSocket = filepath.Join(runDir, "vnc.sock")
	}
	if inst.Firmware == instance.FirmwareUEFI {
		if spec.FirmwareCode, spec.FirmwareVars, err = m.uefi(name, dir, inst.SecureBoot); err != nil {
			return err
		}
	}
	if inst.Agent && !m.testNoVsock {
		spec.VsockCID = p.cid
	}
	if inst.CloudInit != nil || inst.Agent {
		if spec.SeedDir, spec.SeedISO, err = m.writeSeed(ctx, inst, dir, agentBin); err != nil {
			return err
		}
	}
	args, err := spec.Args()
	if err != nil {
		return err
	}

	if m.testBeforeLaunch != nil {
		if err := m.testBeforeLaunch(); err != nil {
			return err
		}
	}
	// A Stop that came while the networks, the TPM and the disks were being made has nothing to kill yet: it waits for this
	// function and finds the name free if the start gives up here.
	if p.stopping.Load() {
		return fmt.Errorf("start %s: stopped before QEMU was launched", name)
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "qemu.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	defer logFile.Close() // the child keeps its own descriptor
	p.cmd = exec.Command(m.cfg.QEMUBin, append(append([]string{}, m.cfg.QEMUArgs...), args...)...)
	p.cmd.Stdout, p.cmd.Stderr = logFile, logFile
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // a ^C to the daemon must not reach the guests
	if err := p.cmd.Start(); err != nil {
		return fmt.Errorf("start qemu: %w", err)
	}
	p.pidv.Store(int32(p.cmd.Process.Pid))
	go func() {
		err := p.cmd.Wait()
		close(p.done)
		m.onExit(p, dir, runDir, err)
		close(p.exited)
	}()

	mon, err := m.connect(ctx, p, spec.QMPSocket)
	if err != nil {
		p.silent.Store(true)
		p.stopping.Store(true)
		p.kill()
		<-p.exited
		return fmt.Errorf("start %s: %w\n%s", name, err, logTail(logFile.Name()))
	}
	p.mon.Store(mon)
	go m.followEvents(p)
	lg := m.openConsoleLog(name, dir)
	lg.Mark("instance started")
	if c, err := openConsole(spec.SerialSocket, lg); err != nil {
		lg.Close()
		m.cfg.Logf("%s: %v (the instance runs, but has no console)", name, err)
	} else {
		p.console.Store(c)
	}

	if load != nil {
		err := runJob(ctx, mon, "snapshot-load", map[string]any{"tag": load.tag, "vmstate": qemu.SystemNode, "devices": load.nodes})
		if err == nil {
			err = mon.Execute(ctx, "cont", nil, nil)
		}
		if err != nil {
			p.silent.Store(true)
			p.stopping.Store(true)
			p.kill()
			<-p.exited
			return fmt.Errorf("start %s from the snapshot %q: %w", name, load.tag, err)
		}
		lg.Mark("restored from the snapshot %s", load.tag)
	}

	// From here on an exit is reported as an event. One that already happened was suppressed,
	// so it has to be reported through the error instead.
	p.silent.Store(false)
	select {
	case <-p.done:
		<-p.exited
		return fmt.Errorf("start %s: qemu exited during startup\n%s", name, logTail(logFile.Name()))
	default:
	}

	started = true
	m.cfg.Logf("%s: started (pid %d, accel %s)", name, p.pid(), m.cfg.Accel)
	m.publish(Event{Instance: name, Type: "started", Detail: fmt.Sprintf("pid %d", p.pid())})
	return nil
}

// openConsoleLog opens the instance's console log. A log that cannot be opened costs the record, not the console.
func (m *Manager) openConsoleLog(name, dir string) *logFile {
	lg, err := openLog(dir, maxLogBytes)
	if err != nil {
		m.cfg.Logf("%s: no console log: %v", name, err)
		return nil
	}
	return lg
}

// freeCID returns the lowest vsock context id (3 and up; 0 to 2 are reserved) that no running
// instance has. The caller holds m.mu.
func (m *Manager) freeCID() uint32 {
	used := make(map[uint32]bool, len(m.running))
	for _, p := range m.running {
		used[p.cid] = true
	}
	cid := uint32(3)
	for used[cid] {
		cid++
	}
	return cid
}

// checkAgent says why an instance with an agent cannot start here, before QEMU is asked to, and
// returns the agent binary the guest is given.
func (m *Manager) checkAgent(name string) (string, error) {
	if m.cfg.AgentBinary == nil {
		return "", fmt.Errorf("start %s: it has agent: true, but this daemon has no agent binary to give it", name)
	}
	if !m.testNoVsock {
		f, err := os.OpenFile(m.cfg.VsockDevice, os.O_RDWR, 0)
		if err != nil {
			hint := "load the kernel module with: modprobe vhost_vsock"
			if errors.Is(err, os.ErrPermission) {
				hint = "the daemon's user needs read-write access to it"
			}
			return "", fmt.Errorf("start %s: it has agent: true, which needs %s on the host: %v (%s)", name, m.cfg.VsockDevice, err, hint)
		}
		f.Close()
	}
	bin, err := m.cfg.AgentBinary() // after the device check: it may copy a large file
	if err != nil {
		return "", fmt.Errorf("start %s: preparing the agent binary: %w", name, err)
	}
	if st, err := os.Stat(bin); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("start %s: the agent binary %s is not a readable file", name, bin)
	}
	return bin, nil
}

// notRunning is the error for an operation that needs a running instance: "not found" when there
// is no such instance at all, since "not running" would send the caller to start something that
// does not exist.
func (m *Manager) notRunning(name string) error {
	if _, err := m.store.Get(name); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", ErrNotRunning, name)
}

// DialVNC connects to the graphical console of a running instance: a stream of the RFB protocol
// that any VNC client (or noVNC through the daemon) can speak. QEMU's VNC server has no
// password, which is safe because the socket lives in a directory only the daemon's user can enter.
func (m *Manager) DialVNC(ctx context.Context, name string) (net.Conn, error) {
	m.mu.Lock()
	p, ok := m.running[name]
	m.mu.Unlock()
	if !ok {
		return nil, m.notRunning(name)
	}
	inst, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if !inst.VNC {
		return nil, fmt.Errorf("%w: %s was created without vnc: true", ErrNoVNC, name)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", filepath.Join(m.runtimeDir(name), "vnc.sock"))
	if err != nil {
		select {
		case <-p.done:
			return nil, fmt.Errorf("%w: %s", ErrNotRunning, name)
		default:
		}
		return nil, fmt.Errorf("connect to the graphical console of %s: %w", name, err)
	}
	return c, nil
}

// DialAgent connects to the agent inside a running instance. The agent starts late in the
// guest's boot (and in a fresh guest only after cloud-init has installed it), so with wait it
// keeps trying for that long; a wait of zero tries once.
func (m *Manager) DialAgent(ctx context.Context, name string, wait time.Duration) (net.Conn, error) {
	m.mu.Lock()
	p, ok := m.running[name]
	m.mu.Unlock()
	if !ok {
		return nil, m.notRunning(name)
	}
	if p.cid == 0 {
		return nil, fmt.Errorf("%w: %s was created without agent: true", ErrNoAgent, name)
	}
	deadline := time.Now().Add(wait)
	for {
		actx, cancel := context.WithTimeout(ctx, agentDialTimeout)
		c, err := m.cfg.DialAgent(actx, p.cid)
		cancel()
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w: %s does not answer (%v); the guest may still be booting (wait for it with --wait), "+
				"or its agent is not installed (see 'bunk console %s')", ErrAgentUnreachable, name, err, name)
		}
		select {
		case <-time.After(agentRetryEvery):
		case <-p.done:
			return nil, fmt.Errorf("%w: %s", ErrNotRunning, name)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// writeSeed renders the instance's cloud-init data and returns what QEMU presents to the guest: the
// directory, as a volume, when QEMU has the vvfat driver, otherwise an ISO 9660 image of it.
func (m *Manager) writeSeed(ctx context.Context, inst *instance.Instance, dir, agentBin string) (seedDir, seedISO string, err error) {
	ok, err := m.supportsVVFAT(ctx)
	if err != nil {
		return "", "", fmt.Errorf("start %s: checking QEMU for cloud-init support: %w", inst.Name, err)
	}
	seed := filepath.Join(dir, "seed")
	if err := cloudinit.Write(seed, inst.Name, inst.CreatedAt, inst.CloudInit); err != nil {
		return "", "", fmt.Errorf("start %s: writing cloud-init data: %w", inst.Name, err)
	}
	if inst.Agent {
		err = cloudinit.InstallAgent(seed, agentBin)
	} else {
		err = cloudinit.RemoveAgent(seed) // an earlier start may have had one
	}
	if err != nil {
		return "", "", fmt.Errorf("start %s: preparing the guest agent: %w", inst.Name, err)
	}
	if ok {
		return seed, "", nil
	}
	img := filepath.Join(dir, "seed.iso")
	if err := writeSeedISO(seed, img, inst.CreatedAt); err != nil {
		return "", "", fmt.Errorf("start %s: this QEMU build has no vvfat driver, and building the cloud-init image instead failed: %w", inst.Name, err)
	}
	return "", img, nil
}

// writeSeedISO packs the seed directory into an ISO 9660 image, in place and all at once. It is stamped with
// the instance's creation time so the same seed gives the same image.
func writeSeedISO(seed, dst string, created time.Time) error {
	files, err := iso9660.FromDir(seed)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(iso9660.Write(pw, files, "cidata", created)) }()
	err = fsutil.WriteFileFrom(dst, pr, 0o600) // the seed may hold secrets
	pr.CloseWithError(err)                     // unblocks the writer if the copy failed first
	return err
}

// supportsVVFAT asks the QEMU binary once; a failure to run it is not remembered, as it may be passing.
func (m *Manager) supportsVVFAT(ctx context.Context) (bool, error) {
	m.vvfatMu.Lock()
	defer m.vvfatMu.Unlock()
	if m.vvfatKnown {
		return m.vvfat, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ok, err := m.cfg.HasVVFAT(cctx)
	if err != nil {
		return false, err
	}
	m.vvfat, m.vvfatKnown = ok, true
	return ok, nil
}

// attach prepares the instance's network and returns the NIC QEMU is given.
func (m *Manager) attach(p *proc, inst *instance.Instance) (qemu.NIC, netip.Addr, error) {
	if inst.Network == "" || inst.Network == network.UserNetwork {
		return qemu.NIC{MAC: inst.MAC, User: true}, netip.Addr{}, nil
	}
	if m.cfg.Networks == nil {
		return qemu.NIC{}, netip.Addr{}, fmt.Errorf("%s is on network %q but networking is not available", inst.Name, inst.Network)
	}
	p.network = inst.Network
	att, err := m.cfg.Networks.Attach(inst.Network, inst.Name, inst.MAC)
	if err != nil {
		p.network = "" // nothing to undo
		return qemu.NIC{}, netip.Addr{}, fmt.Errorf("start %s: %w", inst.Name, err)
	}
	if att.Addr.IsValid() {
		m.cfg.Logf("%s: network %s, address %s", inst.Name, inst.Network, att.Addr)
	}
	return qemu.NIC{MAC: inst.MAC, Tap: att.Tap}, att.Addr, nil
}

// attachExtra prepares an extra interface: the tap on its network, or QEMU's user networking.
func (m *Manager) attachExtra(p *proc, name string, x instance.NIC) (qemu.NIC, error) {
	n := qemu.NIC{ID: qemu.NICID(x.Network), MAC: x.MAC}
	if x.Network == network.UserNetwork {
		n.User = true
		return n, nil
	}
	if m.cfg.Networks == nil {
		return qemu.NIC{}, fmt.Errorf("%s has an interface on network %q but networking is not available", name, x.Network)
	}
	att, err := m.cfg.Networks.Attach(x.Network, name, x.MAC)
	if err != nil {
		return qemu.NIC{}, fmt.Errorf("start %s: %w", name, err)
	}
	p.addExtra(x.Network)
	if att.Addr.IsValid() {
		m.cfg.Logf("%s: network %s, address %s", name, x.Network, att.Addr)
	}
	n.Tap = att.Tap
	return n, nil
}

// publishPorts sets up the instance's published ports. On the user network QEMU forwards them itself;
// on a bunk network the daemon listens on the host and relays to the instance's address. The listening
// happens before the guest starts, so a port that is taken fails the start.
func (m *Manager) publishPorts(p *proc, inst *instance.Instance, nic *qemu.NIC, addr netip.Addr) error {
	ports := inst.PortMaps()
	if len(ports) == 0 {
		return nil
	}
	if nic.User {
		for _, pm := range ports {
			nic.Forwards = append(nic.Forwards, qemu.Forward{Proto: pm.Proto, HostIP: pm.HostIP, HostPort: pm.HostPort, GuestPort: pm.GuestPort})
		}
		return nil
	}
	f, err := m.startForwarder(inst.Name, inst.Network, ports, addr)
	if err != nil {
		return err
	}
	p.fwd = f
	return nil
}

func (m *Manager) startForwarder(name, networkName string, ports []instance.PortMap, addr netip.Addr) (*portfwd.Forwarder, error) {
	if !addr.IsValid() {
		return nil, fmt.Errorf("start %s: ports cannot be published on network %q: it is bridged to the host's network, so bunk does not know the instance's address (use a nat network or the user network)", name, networkName)
	}
	maps := portfwd.ForPorts(ports, addr)
	f, err := portfwd.Start(maps, m.cfg.Logf)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return f, nil
}

// detach removes the host side of an instance's network once it is not running.
func (m *Manager) detach(netName, instance string) {
	if netName != "" && m.cfg.Networks != nil {
		m.cfg.Networks.Detach(netName, instance)
	}
}

// connect dials the QMP socket, which appears shortly after QEMU starts.
func (m *Manager) connect(ctx context.Context, p *proc, socket string) (*qmp.Client, error) {
	timeout := qmpConnectTimeout
	if m.testQMPTimeout > 0 {
		timeout = m.testQMPTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		c, err := qmp.Dial(dctx, socket)
		cancel()
		if err == nil {
			return c, nil
		}
		select {
		case <-p.done:
			return nil, errors.New("qemu exited before its monitor came up")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("monitor did not come up within %s: %w", timeout, err)
		}
	}
}

// followEvents turns QMP events into bunk events and ejects the install ISO once the guest
// has reset or shut down for the first time after an install boot.
func (m *Manager) followEvents(p *proc) {
	defer close(p.eventsDone)
	for e := range p.mon.Load().Events() {
		m.publish(Event{Instance: p.name, Type: "qmp", Detail: e.Name})
		switch e.Name {
		case "RESET":
			m.ejectISO(p)
		case "SHUTDOWN":
			// QEMU is about to exit, so there is nothing to eject; just make sure the
			// next start boots the installed disk without the ISO.
			m.forgetISO(p)
		}
	}
}

func (m *Manager) ejectISO(p *proc) {
	p.mu.Lock()
	attached := p.isoAttached
	p.mu.Unlock()
	if !attached {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ejectTimeout)
	defer cancel()
	if err := removeMedium(ctx, p); err != nil {
		m.cfg.Logf("%s: eject: %v", p.name, err)
		m.publish(Event{Instance: p.name, Type: "iso-eject-failed", Detail: err.Error()})
		return
	}
	m.forgetISO(p)
	m.publish(Event{Instance: p.name, Type: "iso-ejected"})
}

// removeMedium takes whatever is in the CD-ROM drive out. The tray is opened with force because a
// guest may have locked it.
func removeMedium(ctx context.Context, p *proc) error {
	mon := p.mon.Load()
	if mon == nil {
		return errors.New("the monitor is not connected yet")
	}
	if err := mon.Execute(ctx, "blockdev-open-tray", map[string]any{"id": qemu.CDROMID, "force": true}, nil); err != nil {
		return fmt.Errorf("open the tray: %w", err)
	}
	if err := mon.Execute(ctx, "blockdev-remove-medium", map[string]any{"id": qemu.CDROMID}, nil); err != nil {
		return fmt.Errorf("remove the medium: %w", err)
	}
	return nil
}

// forgetISO records that the install ISO is gone, so later starts do not attach it.
func (m *Manager) forgetISO(p *proc) {
	p.mu.Lock()
	attached := p.isoAttached
	p.isoAttached = false
	p.mu.Unlock()
	if !attached {
		return
	}
	m.recMu.Lock()
	defer m.recMu.Unlock()
	inst, err := m.store.Get(p.name)
	if err != nil {
		m.cfg.Logf("%s: forget ISO: %v", p.name, err)
		return
	}
	inst.ISOAttached = false
	if err := m.store.Save(inst); err != nil {
		m.cfg.Logf("%s: save: %v", p.name, err)
	}
}

// onExit runs when the QEMU process has exited, however that happened.
func (m *Manager) onExit(p *proc, dir, runDir string, waitErr error) {
	if p.released.Load() {
		return // the daemon let go of it: whoever took it over owns the runtime directory
	}
	if mon := p.mon.Load(); mon != nil {
		select { // let the last events (SHUTDOWN) be handled before reporting
		case <-p.eventsDone:
		case <-time.After(5 * time.Second):
		}
		mon.Close()
	}
	if c := p.console.Load(); c != nil {
		c.end(ErrConsoleClosed)
	}
	os.RemoveAll(runDir)
	m.detach(p.network, p.name)
	for _, n := range p.extraNets() {
		m.detach(n, p.name)
	}
	p.fwd.Close()
	stopTPM(p.tpmPID, dir)
	m.mu.Lock()
	delete(m.running, p.name)
	m.mu.Unlock()

	switch {
	case p.silent.Load():
	case p.stopping.Load():
		m.publish(Event{Instance: p.name, Type: "stopped", Detail: "stopped"})
	case p.adopted: // not our child: there is no exit status to tell a crash from a shutdown
		m.publish(Event{Instance: p.name, Type: "stopped", Detail: "exited"})
	case waitErr == nil:
		m.publish(Event{Instance: p.name, Type: "stopped", Detail: "guest shut down"})
	default:
		m.cfg.Logf("%s: qemu died: %v", p.name, waitErr)
		m.publish(Event{Instance: p.name, Type: "crashed", Detail: fmt.Sprintf("%v: %s", waitErr, logTail(filepath.Join(dir, "qemu.log")))})
	}
}

// Stop asks the guest to power down and waits up to the grace period, then kills QEMU.
// With force it kills immediately. It reports whether the process had to be killed.
func (m *Manager) Stop(ctx context.Context, name string, force bool) (killed bool, err error) {
	m.mu.Lock()
	p, ok := m.running[name]
	m.mu.Unlock()
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrNotRunning, name)
	}
	p.stopping.Store(true)
	if p.startDone != nil {
		// Start is still building the VM, and cannot be killed yet: it looks at `stopping` before it launches QEMU and
		// gives up, or, when QEMU was launched, finishes and lets this stop go on. Either way this waits for it.
		select {
		case <-p.startDone:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		m.mu.Lock()
		cur := m.running[name]
		m.mu.Unlock()
		if cur != p {
			return false, nil // the start gave up because of this stop (or the VM has exited meanwhile): nothing is running
		}
	}

	if mon := p.mon.Load(); !force && mon != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second) // a hung QEMU must not block the stop
		err := mon.Execute(cctx, "system_powerdown", nil, nil)
		cancel()
		if err == nil {
			t := time.NewTimer(m.cfg.StopGrace)
			defer t.Stop()
			select {
			case <-p.exited:
				return false, nil
			case <-t.C:
			case <-ctx.Done():
			}
		}
	}
	p.kill()
	<-p.exited
	return true, nil
}

// Close stops every running instance, gracefully, in parallel. Call it when the daemon exits.
func (m *Manager) Close(ctx context.Context) {
	m.mu.Lock()
	names := make([]string, 0, len(m.running))
	for n := range m.running {
		names = append(names, n)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Stop(ctx, n, false); err != nil && !errors.Is(err, ErrNotRunning) {
				m.cfg.Logf("%s: stop: %v", n, err)
			}
		}()
	}
	wg.Wait()
}

// StartAutostart starts every instance marked autostart, logging failures.
func (m *Manager) StartAutostart(ctx context.Context) {
	all, err := m.store.List()
	if err != nil {
		m.cfg.Logf("autostart: %v", err)
	}
	for _, i := range all {
		if !i.Autostart || i.Kind == instance.KindContainer || m.isRunning(i.Name) {
			continue
		}
		if err := m.Start(ctx, i.Name); err != nil {
			m.cfg.Logf("autostart %s: %v", i.Name, err)
		}
	}
}

// strayProcess reports a live QEMU process for this instance that this daemon does not own,
// for example one left over from a previous daemon. It is recognized by the pid file and by
// the process name QEMU was started with.
func strayProcess(runDir, name string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(runDir, "pid"))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return 0, false
	}
	return pid, bytes.Contains(cmdline, []byte(name+",process=bunk-"+name))
}

func logTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(b) > logTailBytes {
		b = b[len(b)-logTailBytes:]
	}
	return strings.TrimSpace(string(b))
}
