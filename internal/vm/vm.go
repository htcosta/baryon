// Package vm supervises baryon instances: it creates their disks, runs QEMU as a child
// process, follows its QMP events and stops it again.
package vm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htcosta/baryon/internal/agent"
	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/image"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/qemu"
)

// Errors returned by Manager.
var (
	ErrRunning    = errors.New("instance is running")
	ErrNotRunning = errors.New("instance is not running")
	ErrInvalid    = errors.New("invalid instance")
	ErrNoAgent    = errors.New("instance has no guest agent")

	// ErrAgentUnreachable means the instance has an agent that did not answer: the guest may still
	// be booting, or the agent is not installed or not running.
	ErrAgentUnreachable = errors.New("guest agent unreachable")
)

// State of an instance.
type State string

const (
	StateStopped State = "stopped"
	StateRunning State = "running"
	StateUnknown State = "unknown" // a container whose Podman does not answer
)

// Config configures a Manager.
type Config struct {
	StorageRoot string // e.g. /var/lib/baryon
	RuntimeDir  string // e.g. /run/baryon: sockets and pid files live below it

	QEMUBin   string        // default qemu-system-x86_64
	QEMUImg   disk.QemuImg  // default qemu-img
	QEMUArgs  []string      // extra arguments placed before the generated ones (e.g. -L datadir)
	Accel     string        // qemu.AccelKVM, qemu.AccelTCG, or empty to use KVM when /dev/kvm exists
	StopGrace time.Duration // how long a graceful stop may take before the process is killed; default 30s

	// SwtpmBin is the software TPM for instances with tpm: true; default "swtpm".
	SwtpmBin string
	// HasVVFAT says whether QEMU can present the cloud-init seed directory as a disk; asked when an
	// instance with cloud_init is started, and the answer is remembered. Default: ask the QEMU binary.
	HasVVFAT func(ctx context.Context) (bool, error)

	// AgentBinary returns the baryon executable that instances with agent: true are given, as the
	// file their guests run as "bn agent". It is called each time such an instance starts and
	// should return a copy that stays put while the daemon runs. Nil means no instance can have
	// an agent.
	AgentBinary func() (string, error)
	// Firmware is the UEFI (OVMF) pair VMs can boot with; the zero value means this host has none, and
	// new VMs then use BIOS. The cli looks for it when the daemon starts.
	Firmware qemu.Firmware
	// VsockDevice is the host device QEMU needs for vsock. Default /dev/vhost-vsock.
	VsockDevice string
	// DialAgent connects to the agent of the guest with a vsock context id. Default agent.Dial.
	DialAgent func(ctx context.Context, cid uint32) (net.Conn, error)

	// UserRuntimeRoot is where a user's desktop session keeps its sockets, below a directory named by their uid. Default /run/user.
	UserRuntimeRoot string
	// SetTapOwner lets a user open a tap device (the QEMU of a VM with a window runs as them). Nil leaves taps as they are.
	SetTapOwner func(tap string, uid, gid uint32) error

	// Networks connects instances to baryon networks. Nil leaves only QEMU's built-in
	// user-mode networking, which needs no privileges.
	Networks Networks

	Logf func(format string, args ...any)
}

// Networks is what the Manager needs from the network layer (see package network).
type Networks interface {
	Has(name string) bool
	Attach(netName, instance, mac string) (network.Attachment, error)
	Detach(netName, instance string)
	Release(netName, instance string)
	Addr(netName, instance string) (netip.Addr, bool)
}

// Info is an instance with its runtime state.
type Info struct {
	*instance.Instance
	State State  `json:"state"`
	PID   int    `json:"pid,omitempty"`
	IP    string `json:"ip,omitempty"` // address on its baryon network, if it has one
	// Pending are the fields changed while it runs that it will only get at its next start (cpus, ports ...).
	Pending []string `json:"pending,omitempty"`
}

// Event is something that happened to an instance.
type Event struct {
	Time     time.Time `json:"time"`
	Instance string    `json:"instance"`
	Type     string    `json:"type"` // started, stopped, crashed, iso-ejected, qmp
	Detail   string    `json:"detail,omitempty"`
}

// Manager owns the instances of one host.
type Manager struct {
	cfg    Config
	store  *instance.Store
	images *image.Store

	vvfatMu    sync.Mutex
	vvfatKnown bool
	vvfat      bool

	testQMPTimeout   time.Duration                            // tests: how long to wait for a monitor to come up
	testNoVsock      bool                                     // tests: seed the agent but attach no vsock device, for hosts without vhost_vsock
	testLchown       func(path string, uid, gid int) error    // tests: instead of changing who owns a file
	testRunAs        func(cmd *exec.Cmd, w *windowUser) error // tests: instead of making the command run as the user
	testBeforeLaunch func() error                             // tests: runs in Start just before QEMU would be launched; an error aborts the start
	testInDelete     func()                                   // tests: runs in Delete once the name is marked, before anything is removed

	recMu sync.Mutex // serialises read-modify-write of an instance record (Update, forgetISO)

	mu       sync.Mutex
	running  map[string]*proc
	deleting map[string]bool // names being deleted, so a Start cannot begin between Delete's check and its removal; guarded by mu
	subs     map[chan Event]struct{}
}

// New returns a Manager.
func New(cfg Config) *Manager {
	if cfg.QEMUBin == "" {
		cfg.QEMUBin = "qemu-system-x86_64"
	}
	if cfg.SwtpmBin == "" {
		cfg.SwtpmBin = "swtpm"
	}
	if cfg.StopGrace == 0 {
		cfg.StopGrace = 30 * time.Second
	}
	if cfg.Accel == "" {
		cfg.Accel = qemu.AccelTCG
		if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
			f.Close()
			cfg.Accel = qemu.AccelKVM
		}
	}
	if cfg.HasVVFAT == nil {
		bin, extra := cfg.QEMUBin, cfg.QEMUArgs
		cfg.HasVVFAT = func(ctx context.Context) (bool, error) { return qemu.HasVVFAT(ctx, bin, extra...) }
	}
	if cfg.VsockDevice == "" {
		cfg.VsockDevice = "/dev/vhost-vsock"
	}
	if cfg.DialAgent == nil {
		cfg.DialAgent = agent.Dial
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	m := &Manager{
		cfg:      cfg,
		store:    &instance.Store{Root: cfg.StorageRoot},
		images:   &image.Store{Root: cfg.StorageRoot},
		running:  map[string]*proc{},
		deleting: map[string]bool{},
		subs:     map[chan Event]struct{}{},
	}
	if err := m.store.Harden(); err != nil {
		cfg.Logf("tightening permissions of existing instances: %v", err)
	}
	return m
}

// Subscribe returns a channel of events and a function that ends the subscription. A reader
// that falls behind loses events rather than blocking the manager.
func (m *Manager) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	m.mu.Lock()
	m.subs[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		if _, ok := m.subs[ch]; ok {
			delete(m.subs, ch)
			close(ch)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) publish(e Event) {
	e.Time = time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

func (m *Manager) instanceDir(name string) (string, error) { return m.store.Dir(name) }

// Create makes a new, stopped instance: it reserves the name, makes the disk and records
// what it learned (MAC address, which image version was used).
func (m *Manager) Create(ctx context.Context, spec instance.Spec) (*instance.Instance, error) {
	if spec.Kind == instance.KindContainer {
		return nil, fmt.Errorf("%w: %s is a container, not a VM", ErrInvalid, spec.Name)
	}
	spec = spec.WithDefaults()
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := m.useImageKernel(&spec, ""); err != nil {
		return nil, err
	}
	for field, p := range map[string]string{"iso": spec.ISO, "kernel": spec.Kernel, "initrd": spec.Initrd} {
		if p == "" {
			continue
		}
		if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: %s %q is not a readable file", ErrInvalid, field, p)
		}
	}

	if spec.Network == "" {
		spec.Network = network.UserNetwork
		if m.cfg.Networks != nil && m.cfg.Networks.Has(network.DefaultNetwork) {
			spec.Network = network.DefaultNetwork
		}
	}
	if spec.Network != network.UserNetwork && (m.cfg.Networks == nil || !m.cfg.Networks.Has(spec.Network)) {
		return nil, fmt.Errorf("%w: network %q is not configured (use %q for QEMU's built-in networking)", ErrInvalid, spec.Network, network.UserNetwork)
	}

	spec.NICs = slices.Clone(spec.NICs) // the caller's slice is not ours to fill in
	for i, n := range spec.NICs {
		if n.Network != network.UserNetwork && (m.cfg.Networks == nil || !m.cfg.Networks.Has(n.Network)) {
			return nil, fmt.Errorf("%w: network %q (interface %d) is not configured (use %q for QEMU's built-in networking)", ErrInvalid, n.Network, i, network.UserNetwork)
		}
		if spec.NICs[i].MAC == "" {
			mac, err := qemu.RandomMAC(rand.Reader)
			if err != nil {
				return nil, err
			}
			spec.NICs[i].MAC = mac
		}
	}
	switch {
	case spec.Kind != instance.KindVM:
		// microVMs boot a kernel directly: no firmware
	case spec.SecureBoot && !m.cfg.Firmware.SecureBootReady():
		return nil, fmt.Errorf("%w: Secure Boot needs OVMF with a *.secboot.fd code and a variable store with Microsoft's keys enrolled, and this host has "+
			"none: install ovmf (Debian, Ubuntu: OVMF_VARS_4M.ms.fd) or edk2-ovmf (AlmaLinux, Fedora: OVMF_VARS.secboot.fd), or name them in qemu.firmware (secure_vars)", ErrInvalid)
	case spec.SecureBoot:
		spec.Firmware = instance.FirmwareUEFI
	case spec.Firmware == "" && m.cfg.Firmware.Usable():
		spec.Firmware = instance.FirmwareUEFI
	case spec.Firmware == "":
		spec.Firmware = instance.FirmwareBIOS
	case spec.Firmware == instance.FirmwareUEFI && !m.cfg.Firmware.Usable():
		return nil, fmt.Errorf("%w: no UEFI firmware (OVMF) was found on this host: install it (e.g. the ovmf or edk2-ovmf package), "+
			"or name the files in qemu.firmware in the configuration", ErrInvalid)
	}

	mac, err := qemu.RandomMAC(rand.Reader)
	if err != nil {
		return nil, err
	}
	inst := &instance.Instance{Spec: spec, MAC: mac, CreatedAt: time.Now().UTC().Truncate(time.Second), ISOAttached: spec.ISO != ""}
	if spec.Display == instance.DisplayWindow {
		id, err := ownerOf(ctx)
		if err != nil {
			return nil, err
		}
		inst.OwnerUID, inst.OwnerGID = id.UID, id.GID
	}

	var goldenPath string
	if spec.Image != "" {
		p, meta, err := m.images.Disk(spec.Image)
		if err != nil {
			return nil, err
		}
		goldenPath, inst.ImageTag = p, meta.Tag
	}

	if err := m.store.Create(inst); err != nil { // reserves the name
		return nil, err
	}
	dir, _ := m.store.Dir(spec.Name)
	if spec.Firmware == instance.FirmwareUEFI {
		if err := fsutil.CopyFileAtomic(filepath.Join(dir, "nvram.fd"), m.varsTemplate(spec.SecureBoot), 0o600); err != nil {
			_ = m.store.Delete(spec.Name)
			return nil, fmt.Errorf("create the UEFI variable store: %w", err)
		}
	}
	diskPath := filepath.Join(dir, "disk.qcow2")
	switch {
	case spec.ISO != "":
		err = m.cfg.QEMUImg.Create(ctx, diskPath, int64(spec.Disk))
	case spec.Clone == instance.CloneLinked:
		err = m.cfg.QEMUImg.CloneLinked(ctx, goldenPath, diskPath, int64(spec.Disk))
	default:
		err = m.cfg.QEMUImg.CloneFull(ctx, goldenPath, diskPath, int64(spec.Disk))
	}
	if err != nil {
		_ = m.store.Delete(spec.Name) // do not leave a half-made instance behind
		if strings.Contains(err.Error(), "smaller than") {
			err = fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		return nil, fmt.Errorf("create disk: %w", err)
	}
	return inst, nil
}

// varsTemplate is the variable store a new UEFI VM starts from: with Microsoft's keys when Secure Boot is on.
func (m *Manager) varsTemplate(secureBoot bool) string {
	if secureBoot {
		return m.cfg.Firmware.SecureVars
	}
	return m.cfg.Firmware.Vars
}

// useImageKernel fills in the kernel, initrd and command line of a microVM that named none, from the
// image it boots: the kernel taken out of it at import. tag selects the image version, empty for the
// newest. A kernel the spec names is used as given, and what the spec leaves empty is the image's.
func (m *Manager) useImageKernel(spec *instance.Spec, tag string) error {
	if spec.Kind != instance.KindMicroVM || spec.Image == "" || spec.Kernel != "" {
		return nil
	}
	bf, err := m.images.BootFiles(spec.Image, tag)
	if err != nil {
		if errors.Is(err, image.ErrNotFound) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	spec.Kernel = bf.Kernel
	if spec.Initrd == "" {
		spec.Initrd = bf.Initrd
	}
	if spec.Cmdline == "" {
		spec.Cmdline = bf.Cmdline()
	}
	return nil
}

// Get returns one instance with its state.
func (m *Manager) Get(name string) (*Info, error) {
	inst, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	return m.info(inst), nil
}

// List returns all instances with their state.
func (m *Manager) List() ([]*Info, error) {
	all, err := m.store.List()
	out := make([]*Info, 0, len(all))
	for _, i := range all {
		if i.Kind != instance.KindContainer { // containers have their own manager
			out = append(out, m.info(i))
		}
	}
	return out, err
}

func (m *Manager) info(i *instance.Instance) *Info {
	m.mu.Lock()
	p, running := m.running[i.Name]
	m.mu.Unlock()
	out := &Info{Instance: i, State: StateStopped}
	if running {
		out.State, out.PID, out.Pending = StateRunning, p.pid(), p.pendingList()
	}
	if m.cfg.Networks != nil && i.Network != "" && i.Network != network.UserNetwork {
		if a, ok := m.cfg.Networks.Addr(i.Network, i.Name); ok {
			out.IP = a.String()
		}
	}
	return out
}

// Delete removes a stopped instance and its disk.
func (m *Manager) Delete(name string) error {
	m.mu.Lock()
	_, running := m.running[name]
	if !running && m.deleting[name] {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s is already being deleted", ErrInvalid, name)
	}
	if !running {
		m.deleting[name] = true // from here a Start of this name is refused until the removal is done
	}
	m.mu.Unlock()
	if running {
		return fmt.Errorf("%w: stop %s first", ErrRunning, name)
	}
	defer func() {
		m.mu.Lock()
		delete(m.deleting, name)
		m.mu.Unlock()
	}()
	if m.testInDelete != nil {
		m.testInDelete()
	}
	inst, err := m.store.Get(name)
	if err != nil {
		return err
	}
	if err := m.store.Delete(name); err != nil {
		return err
	}
	if m.cfg.Networks != nil {
		for _, n := range append([]string{inst.Network}, nicNetworks(inst)...) {
			if n != "" && n != network.UserNetwork {
				m.cfg.Networks.Release(n, name)
			}
		}
	}
	return nil
}

// nicNetworks lists the networks of the instance's extra interfaces.
func nicNetworks(inst *instance.Instance) []string {
	out := make([]string, 0, len(inst.NICs))
	for _, n := range inst.NICs {
		out = append(out, n.Network)
	}
	return out
}
