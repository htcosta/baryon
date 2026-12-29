// Package container runs baryon's container instances on the host's Podman. Podman
// owns the containers: baryon keeps only the instance record (the desired spec) and asks it
// for the state, so containers and their state survive a daemon restart.
package container

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcosta/baryon/internal/agent"
	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/podman"
	"github.com/htcosta/baryon/internal/portfwd"
	"github.com/htcosta/baryon/internal/vm"
)

// Labels baryon puts on the containers it makes. The managed label is how baryon finds them; the spec
// label records what the container was made from, so a changed spec is noticed at the next start.
const (
	LabelManaged  = "baryon.managed"
	LabelInstance = "baryon.instance"
	LabelSpec     = "baryon.spec"
)

// ErrNoPodman means no Podman answered, so no container operation can proceed.
var ErrNoPodman = errors.New("no Podman available")

// Networks is the part of baryon's networking a container needs when it joins a baryon network.
type Networks interface {
	Has(name string) bool
	Resolver(network string) (gateway netip.Addr, domain string, err error)
	AttachContainer(network, instance, mac string, pid int) (network.ContainerAttachment, error)
	Release(network, instance string)
	Addr(network, instance string) (netip.Addr, bool)
}

// Config configures a Manager.
type Config struct {
	// Networks is where containers on a baryon network (not Podman's own) get their address. Nil means there are none.
	Networks    Networks
	StorageRoot string
	Socket      string // Podman's API socket, unix:///path; empty means podman.DefaultSocket
	// Connect reaches Podman; default podman.Connect. It is called again after a failure.
	Connect   func(ctx context.Context, socket string) (*podman.Client, error)
	StopGrace time.Duration // how long a stop waits before Podman kills the container; default 10s
	Logf      func(format string, args ...any)
}

// Manager manages container instances.
type Manager struct {
	cfg   Config
	store *instance.Store

	base   context.Context // ends when the manager is closed
	cancel context.CancelFunc

	recMu sync.Mutex // serialises read-modify-write of an instance record

	mu        sync.Mutex
	client    *podman.Client
	following context.CancelFunc   // ends the follower of client's events; it goes with the client
	opLocks   map[string]*nameLock // one operation at a time on an instance: see lockName
	stopping  map[string]time.Time // names whose stop baryon asked for, to tell a stop from a crash
	started   map[string]time.Time // when baryon last started each, to tell an earlier run's exit event
	subs      map[chan vm.Event]struct{}
	fwds      map[string]*portfwd.Forwarder // published ports of containers on a baryon network
}

// New returns a Manager. It does not contact Podman until it is needed.
func New(cfg Config) *Manager {
	if cfg.Connect == nil {
		cfg.Connect = podman.Connect
	}
	if cfg.StopGrace == 0 {
		cfg.StopGrace = 10 * time.Second
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{cfg: cfg, store: &instance.Store{Root: cfg.StorageRoot}, base: ctx, cancel: cancel,
		stopping: map[string]time.Time{}, started: map[string]time.Time{}, subs: map[chan vm.Event]struct{}{}, fwds: map[string]*portfwd.Forwarder{},
		opLocks: map[string]*nameLock{}}
}

// nameLock serialises the operations on one instance. It is a channel of one so that waiting can be given up with the context.
type nameLock struct {
	ch   chan struct{}
	refs int // holders and waiters, so the entry is removed when nobody has any use for it
}

// lockName waits until no other Start, Stop, Delete or Update of the instance is running, and returns what ends this one. Each of
// them looks at the container and then changes it, so two at once (a Delete and a Start, say) could leave a container running for
// an instance that is gone. The wait ends with the context.
func (m *Manager) lockName(ctx context.Context, name string) (unlock func(), err error) {
	m.mu.Lock()
	l := m.opLocks[name]
	if l == nil {
		l = &nameLock{ch: make(chan struct{}, 1)}
		m.opLocks[name] = l
	}
	l.refs++
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(m.opLocks, name)
		}
		m.mu.Unlock()
	}
	select {
	case l.ch <- struct{}{}:
		return func() { <-l.ch; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}

// StopAll stops every running container, in parallel, each getting the grace period before Podman kills it. It is
// what the daemon does when it exits and is not to leave instances running.
func (m *Manager) StopAll(ctx context.Context) {
	all, err := m.store.List()
	if err != nil {
		m.cfg.Logf("stopping containers: %v", err)
		return
	}
	var wg sync.WaitGroup
	for _, i := range all {
		if i.Kind != instance.KindContainer {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Stop(ctx, i.Name, false); err != nil && !errors.Is(err, vm.ErrNotRunning) && !errors.Is(err, ErrNoPodman) {
				m.cfg.Logf("%s: stop: %v", i.Name, err)
			}
		}()
	}
	wg.Wait()
}

// Close stops following Podman. Running containers are left running: they belong to Podman.
func (m *Manager) Close() {
	m.cancel()
	m.mu.Lock()
	for name, f := range m.fwds {
		f.Close()
		delete(m.fwds, name)
	}
	m.mu.Unlock()
}

// onBaryonNetwork reports whether the instance joins a baryon network rather than Podman's own.
func onBaryonNetwork(s instance.Spec) bool { return s.Network != instance.NetworkPodman }

// closePorts stops the relay of a container's published ports.
func (m *Manager) closePorts(name string) {
	m.mu.Lock()
	f := m.fwds[name]
	delete(m.fwds, name)
	m.mu.Unlock()
	f.Close()
}

func containerName(instance string) string { return "baryon-" + instance }

// connect returns the client, reaching Podman on first use and again after a failure.
func (m *Manager) connect(ctx context.Context) (*podman.Client, error) {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c != nil {
		return c, nil
	}
	c, err := m.cfg.Connect(ctx, m.cfg.Socket)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoPodman, err)
	}
	m.mu.Lock()
	first := m.client == nil
	var fctx context.Context
	if first {
		m.client = c
		var cancel context.CancelFunc
		fctx, cancel = context.WithCancel(m.base)
		m.following = cancel
	}
	m.mu.Unlock()
	if first {
		m.cfg.Logf("Podman at %s", c.Socket())
		m.startFollowing(ctx, fctx, c)
	}
	return c, nil
}

// subscribeWait bounds how long the first call waits for the event subscription.
const subscribeWait = 5 * time.Second

type subscription struct {
	ch  <-chan podman.Event
	err error
}

// startFollowing subscribes to Podman's events and follows them in the background. It waits
// until Podman has accepted the subscription: the call that triggered it is usually a start,
// and its events must not happen before anyone is listening.
func (m *Manager) startFollowing(ctx, fctx context.Context, c *podman.Client) {
	sub := make(chan subscription, 1)
	go func() {
		ch, err := c.Events(fctx, LabelManaged+"=true")
		sub <- subscription{ch, err}
	}()
	var first subscription
	got := false
	select {
	case first, got = <-sub:
	case <-time.After(subscribeWait): // a slow Podman: carry on, the follower picks the subscription up when it arrives
	case <-ctx.Done():
	}
	go m.follow(fctx, c, first, got, sub)
}

// down forgets Podman after a connection failure, so the next call detects it again. Its follower ends with it: the
// next detection starts its own, and two followers would publish every event twice.
func (m *Manager) down(c *podman.Client) {
	m.mu.Lock()
	if m.client == c {
		m.client = nil
		if m.following != nil {
			m.following()
			m.following = nil
		}
	}
	m.mu.Unlock()
}

// specHash identifies the parts of a spec that are baked into a container. The CPU and memory limits are not among them:
// Podman changes those on a container, running or not, so a change of limit must never remake the container.
func specHash(s instance.Spec) string {
	h := sha256.New()
	for _, p := range [][]string{{s.Image, s.Network}, s.Command, s.Env, s.Ports, s.Volumes} {
		for _, x := range p {
			h.Write([]byte(x))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// createOptions describes the container. resolv is the file that becomes its /etc/resolv.conf when it joins a
// baryon network, whose DNS Podman knows nothing about.
func createOptions(inst *instance.Instance, resolv string, keep []string) podman.CreateOptions {
	o := podman.CreateOptions{
		Name: containerName(inst.Name), Image: inst.Image, Cmd: inst.Command, Env: inst.Env,
		Labels:      map[string]string{LabelManaged: "true", LabelInstance: inst.Name, LabelSpec: specHash(inst.Spec)},
		MemoryBytes: int64(inst.Memory), NanoCPUs: int64(inst.CPUs) * 1_000_000_000,
	}
	for _, v := range inst.VolumeMounts() {
		o.Binds = append(o.Binds, v.String())
	}
	o.Binds = append(o.Binds, keep...)
	if onBaryonNetwork(inst.Spec) {
		// Podman gives the container nothing but a loopback; the daemon joins it to the bridge once it runs.
		// Its ports are then relayed by the daemon too, as for a VM, because Podman has no network to publish on.
		o.NetworkMode, o.Hostname = "none", inst.Name
		o.Binds = append(o.Binds, resolv+":/etc/resolv.conf:ro,Z") // Z: SELinux keeps a container from files it has not labelled
		return o
	}
	for _, p := range inst.PortMaps() { // Podman would publish on every address when none is given: baryon's default is loopback
		o.Ports = append(o.Ports, podman.PortBinding{HostIP: p.HostIP, HostPort: p.HostPort, ContainerPort: p.GuestPort, Proto: p.Proto})
	}
	return o
}

// Create records a new container instance. Nothing happens in Podman until it is started:
// the image is pulled and the container made then.
func (m *Manager) Create(ctx context.Context, spec instance.Spec) (*instance.Instance, error) {
	spec.Kind = instance.KindContainer
	spec = spec.WithDefaults()
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", vm.ErrInvalid, err)
	}
	inst := &instance.Instance{Spec: spec, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	if onBaryonNetwork(spec) {
		if m.cfg.Networks == nil || !m.cfg.Networks.Has(spec.Network) {
			return nil, fmt.Errorf("%w: network %q is not configured (containers can use %q, Podman's own network, or a baryon nat network)", vm.ErrInvalid, spec.Network, instance.NetworkPodman)
		}
		mac, err := randomMAC()
		if err != nil {
			return nil, err
		}
		inst.MAC = mac
	}
	if err := m.store.Create(inst); err != nil {
		return nil, err
	}
	return inst, nil
}

func (m *Manager) get(name string) (*instance.Instance, error) {
	inst, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if inst.Kind != instance.KindContainer {
		return nil, fmt.Errorf("%w: %s is not a container", vm.ErrInvalid, name)
	}
	return inst, nil
}

// Get returns one container instance with its state.
func (m *Manager) Get(ctx context.Context, name string) (*vm.Info, error) {
	inst, err := m.get(name)
	if err != nil {
		return nil, err
	}
	info := &vm.Info{Instance: inst, State: vm.StateUnknown, IP: m.addrOf(inst)}
	c, err := m.connect(ctx)
	if err != nil {
		return info, nil
	}
	ct, err := c.Inspect(ctx, containerName(name))
	switch {
	case err == nil:
		info.State = vm.StateStopped
		if ct.State.Running {
			info.State, info.PID = vm.StateRunning, ct.State.Pid
		}
	case errors.Is(err, podman.ErrNotFound):
		info.State = vm.StateStopped // never started, or removed behind our back
	default:
		m.down(c)
	}
	return info, nil
}

// addrOf is the address a container holds on its baryon network, if it has one.
func (m *Manager) addrOf(inst *instance.Instance) string {
	if !onBaryonNetwork(inst.Spec) || m.cfg.Networks == nil {
		return ""
	}
	if a, ok := m.cfg.Networks.Addr(inst.Network, inst.Name); ok {
		return a.String()
	}
	return ""
}

// List returns all container instances with their state, asking Podman once.
func (m *Manager) List(ctx context.Context) ([]*vm.Info, error) {
	all, err := m.store.List()
	var mine []*instance.Instance
	for _, i := range all {
		if i.Kind == instance.KindContainer {
			mine = append(mine, i)
		}
	}
	out := make([]*vm.Info, 0, len(mine))
	state := map[string]string{}
	known := false
	if len(mine) > 0 {
		if c, cerr := m.connect(ctx); cerr == nil {
			if l, lerr := c.List(ctx, LabelManaged+"=true"); lerr == nil {
				known = true
				for _, s := range l {
					state[s.Labels[LabelInstance]] = s.State
				}
			} else {
				m.down(c)
			}
		}
	}
	for _, i := range mine {
		info := &vm.Info{Instance: i, State: vm.StateUnknown, IP: m.addrOf(i)}
		if known {
			info.State = vm.StateStopped
			if state[i.Name] == "running" {
				info.State = vm.StateRunning
			}
		}
		out = append(out, info)
	}
	return out, err
}

// Start makes sure the image is there and the container matches the spec, then starts it.
func (m *Manager) Start(ctx context.Context, name string) error {
	unlock, err := m.lockName(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	inst, err := m.get(name)
	if err != nil {
		return err
	}
	c, err := m.connect(ctx)
	if err != nil {
		return err
	}
	if has, err := c.HasImage(ctx, inst.Image); err != nil {
		m.down(c)
		return err
	} else if !has {
		m.cfg.Logf("%s: pulling %s", name, inst.Image)
		if err := c.Pull(ctx, inst.Image, nil); err != nil {
			return err
		}
	}

	cname, want := containerName(name), specHash(inst.Spec)
	ct, err := c.Inspect(ctx, cname)
	var keep []string // the data volumes of a container that is made again
	switch {
	case err == nil && ct.State.Running:
		return fmt.Errorf("%w: %s", vm.ErrRunning, name)
	case err == nil && ct.Config.Labels[LabelManaged] != "true":
		return fmt.Errorf("a container called %s exists and baryon did not make it: remove or rename it, baryon will not replace it", cname)
	case err == nil && ct.Config.Labels[LabelSpec] != want:
		keep = anonymousVolumes(ct, inst.Spec)
		m.cfg.Logf("%s: the spec changed since the container was made: recreating it (%d data volume(s) carried over)", name, len(keep))
		// Without the volumes: an image that declares VOLUME keeps its data in one, and it goes to the new container.
		if err := c.Remove(ctx, ct.ID, false); err != nil {
			return err
		}
		ct = nil
	case err == nil:
		// the same container as the spec says, but its limits may have changed since (they are not part of the hash)
		if cpus, mem := int64(inst.CPUs)*1_000_000_000, int64(inst.Memory); cpus > 0 && mem > 0 && (ct.HostConfig.NanoCpus != cpus || ct.HostConfig.Memory != mem) {
			if err := c.UpdateLimits(ctx, ct.ID, mem, cpus); err != nil {
				return fmt.Errorf("set the limits of %s: %w", name, err)
			}
		}
	case err != nil && !errors.Is(err, podman.ErrNotFound):
		m.down(c)
		return err
	case err != nil:
		ct = nil
	}
	id := ""
	if ct != nil {
		id = ct.ID
	} else {
		resolv := ""
		if onBaryonNetwork(inst.Spec) {
			if resolv, err = m.writeResolv(inst); err != nil {
				return err
			}
		}
		if id, err = c.Create(ctx, createOptions(inst, resolv, keep)); err != nil {
			return fmt.Errorf("create container for %s: %w", name, err)
		}
	}
	m.mu.Lock()
	delete(m.stopping, name)
	m.started[name] = time.Now()
	m.mu.Unlock()
	if err := c.Start(ctx, id); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	if onBaryonNetwork(inst.Spec) {
		if err := m.join(ctx, c, inst, id); err != nil {
			c.Kill(ctx, id) // a container that cannot be reached would only look like it works
			return fmt.Errorf("start %s: %w", name, err)
		}
	}
	return nil
}

// writeResolv writes the file that becomes the container's /etc/resolv.conf: the network's DNS, which also
// resolves the other instances on it.
func (m *Manager) writeResolv(inst *instance.Instance) (string, error) {
	if m.cfg.Networks == nil {
		return "", fmt.Errorf("%s is on network %q but networking is not available", inst.Name, inst.Network)
	}
	gw, domain, err := m.cfg.Networks.Resolver(inst.Network)
	if err != nil {
		return "", fmt.Errorf("start %s: %w", inst.Name, err)
	}
	dir, err := m.store.Dir(inst.Name)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "resolv.conf")
	if err := fsutil.WriteFileAtomic(path, []byte(fmt.Sprintf("nameserver %s\nsearch %s\n", gw, domain)), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// join connects the running container to its baryon network and starts relaying its published ports. It is
// safe to repeat for a container that is already joined (after a daemon restart): the address is the same
// and the link is only reconnected.
func (m *Manager) join(ctx context.Context, c *podman.Client, inst *instance.Instance, id string) error {
	if m.cfg.Networks == nil {
		return fmt.Errorf("network %q is not available", inst.Network)
	}
	ct, err := c.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if !ct.State.Running || ct.State.Pid <= 0 {
		return errors.New("the container exited before it could be connected to its network (see bn logs)")
	}
	mac, err := m.macOf(inst)
	if err != nil {
		return err
	}
	att, err := m.cfg.Networks.AttachContainer(inst.Network, inst.Name, mac, ct.State.Pid)
	if err != nil {
		return err
	}
	m.cfg.Logf("%s: network %s, address %s", inst.Name, inst.Network, att.Addr)
	m.closePorts(inst.Name)
	if ports := inst.PortMaps(); len(ports) > 0 {
		f, err := portfwd.Start(portfwd.ForPorts(ports, att.Addr), m.cfg.Logf)
		if err != nil {
			return err
		}
		m.mu.Lock()
		m.fwds[inst.Name] = f
		m.mu.Unlock()
	}
	return nil
}

// macOf returns the instance's MAC address, making one for a record that has none.
func (m *Manager) macOf(inst *instance.Instance) (string, error) {
	if inst.MAC != "" {
		return inst.MAC, nil
	}
	mac, err := randomMAC()
	if err != nil {
		return "", err
	}
	m.recMu.Lock()
	defer m.recMu.Unlock()
	cur, err := m.store.Get(inst.Name)
	if err != nil {
		return "", err
	}
	if cur.MAC == "" {
		cur.MAC = mac
		if err := m.store.Save(cur); err != nil {
			return "", err
		}
	}
	return cur.MAC, nil
}

func randomMAC() (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2]), nil // the prefix QEMU's own devices use
}

// Reattach joins the containers that run on a baryon network to it again, for a daemon that has just started:
// the bridge may be new, and the relays of published ports died with the old daemon. Failures are logged.
func (m *Manager) Reattach(ctx context.Context) {
	all, err := m.store.List()
	if err != nil {
		m.cfg.Logf("reattach: %v", err)
		return
	}
	var mine []*instance.Instance
	for _, i := range all {
		if i.Kind == instance.KindContainer && onBaryonNetwork(i.Spec) {
			mine = append(mine, i)
		}
	}
	if len(mine) == 0 {
		return
	}
	c, err := m.connect(ctx)
	if err != nil {
		m.cfg.Logf("reattach: %v", err)
		return
	}
	for _, inst := range mine {
		ct, err := c.Inspect(ctx, containerName(inst.Name))
		if err != nil || !ct.State.Running {
			continue
		}
		if err := m.join(ctx, c, inst, ct.ID); err != nil {
			m.cfg.Logf("%s: reconnecting to network %s: %v", inst.Name, inst.Network, err)
		}
	}
}

// Stop asks the container to stop, and Podman kills it after the grace period. With force it
// is killed at once. It reports whether the container had to be killed.
func (m *Manager) Stop(ctx context.Context, name string, force bool) (killed bool, err error) {
	unlock, err := m.lockName(ctx, name)
	if err != nil {
		return false, err
	}
	defer unlock()
	if _, err := m.get(name); err != nil {
		return false, err
	}
	c, err := m.connect(ctx)
	if err != nil {
		return false, err
	}
	cname := containerName(name)
	ct, err := c.Inspect(ctx, cname)
	if errors.Is(err, podman.ErrNotFound) || err == nil && !ct.State.Running {
		return false, fmt.Errorf("%w: %s", vm.ErrNotRunning, name)
	}
	if err != nil {
		m.down(c)
		return false, err
	}
	m.mu.Lock()
	m.stopping[name] = time.Now()
	m.mu.Unlock()
	// A stop that fails leaves the container running: its published ports stay open and its next exit is not "asked for".
	failed := func() {
		m.mu.Lock()
		delete(m.stopping, name)
		m.mu.Unlock()
	}
	if force {
		if err := c.Kill(ctx, ct.ID); err != nil {
			failed()
			return false, err
		}
		m.closePorts(name)
		return true, nil
	}
	if err := c.Stop(ctx, ct.ID, m.cfg.StopGrace); err != nil {
		failed()
		return false, err
	}
	m.closePorts(name)
	after, err := c.Inspect(ctx, ct.ID)
	return err == nil && after.State.ExitCode == 137, nil // 128+SIGKILL: it did not stop in time
}

// Delete removes a stopped container instance and its container.
func (m *Manager) Delete(ctx context.Context, name string) error {
	unlock, err := m.lockName(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	inst, err := m.get(name)
	if err != nil {
		return err
	}
	c, err := m.connect(ctx)
	if err != nil {
		return fmt.Errorf("%w (the container could not be checked or removed, so %s was kept)", err, name)
	}
	ct, err := c.Inspect(ctx, containerName(name))
	switch {
	case err == nil && ct.State.Running:
		return fmt.Errorf("%w: stop %s first", vm.ErrRunning, name)
	case err == nil:
		if err := c.Remove(ctx, ct.ID, true); err != nil && !errors.Is(err, podman.ErrNotFound) {
			return err
		}
	case !errors.Is(err, podman.ErrNotFound):
		m.down(c)
		return err
	}
	if err := m.store.Delete(name); err != nil {
		return err
	}
	if onBaryonNetwork(inst.Spec) && m.cfg.Networks != nil {
		m.cfg.Networks.Release(inst.Network, name)
	}
	return nil
}

// restartFields are the changes a running container only gets after a restart.
var restartFields = []string{"image", "cpus", "memory", "command", "env", "ports", "volumes", "network"}

// Update makes the mutable parts of a container instance match spec: image, cpus, memory,
// command, env, ports, volumes, network and autostart. The container is recreated at the next start if they changed.
func (m *Manager) Update(ctx context.Context, name string, spec instance.Spec, dryRun bool) (*vm.UpdateResult, error) {
	unlock, err := m.lockName(ctx, name) // before recMu, which Start and the others never hold while they wait for this
	if err != nil {
		return nil, err
	}
	defer unlock()
	m.recMu.Lock()
	defer m.recMu.Unlock()
	cur, err := m.get(name)
	if err != nil {
		return nil, err
	}
	if spec.Kind != "" && spec.Kind != instance.KindContainer {
		return nil, fmt.Errorf("%w: %s is a container; its kind cannot change to %s", vm.ErrInvalid, name, spec.Kind)
	}
	spec.Kind = instance.KindContainer
	spec = spec.WithDefaults()
	if err := spec.Validate(); err != nil { // everything in the spec, not only what can change: a VM setting is a mistake
		return nil, fmt.Errorf("%w: %v", vm.ErrInvalid, err)
	}
	if spec.Name != name {
		return nil, fmt.Errorf("%w: the spec is named %q but the instance is %q", vm.ErrInvalid, spec.Name, name)
	}
	next := *cur
	next.Image, next.CPUs, next.Memory, next.Autostart = spec.Image, spec.CPUs, spec.Memory, spec.Autostart
	next.Command, next.Env, next.Ports, next.Volumes = spec.Command, spec.Env, spec.Ports, spec.Volumes
	next.Network = spec.Network
	if onBaryonNetwork(next.Spec) && (m.cfg.Networks == nil || !m.cfg.Networks.Has(next.Network)) {
		return nil, fmt.Errorf("%w: network %q is not configured (containers can use %q or a baryon nat network)", vm.ErrInvalid, next.Network, instance.NetworkPodman)
	}
	if onBaryonNetwork(next.Spec) && next.MAC == "" {
		mac, err := randomMAC()
		if err != nil {
			return nil, err
		}
		next.MAC = mac
	}
	if err := next.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", vm.ErrInvalid, err)
	}
	var changed []string
	diff := func(field string, same bool) {
		if !same {
			changed = append(changed, field)
		}
	}
	diff("image", cur.Image == next.Image)
	diff("cpus", cur.CPUs == next.CPUs)
	diff("memory", cur.Memory == next.Memory)
	diff("command", slices.Equal(cur.Command, next.Command))
	diff("env", slices.Equal(cur.Env, next.Env))
	diff("network", cur.Network == next.Network)
	diff("ports", slices.Equal(cur.Ports, next.Ports))
	diff("volumes", slices.Equal(cur.Volumes, next.Volumes))
	diff("autostart", cur.Autostart == next.Autostart)

	res := &vm.UpdateResult{Changed: changed, DryRun: dryRun}
	if info, err := m.Get(ctx, name); err == nil && info.State == vm.StateRunning {
		// Podman change CPU and memory limits of a running container; nothing else in a spec is that kind.
		if live := slices.Contains(changed, "cpus") || slices.Contains(changed, "memory"); live &&
			next.CPUs > 0 && next.Memory > 0 && !slices.Contains(changed, "image") {
			if c, cerr := m.connect(ctx); cerr == nil {
				if !dryRun {
					cerr = c.UpdateLimits(ctx, containerName(name), int64(next.Memory), int64(next.CPUs)*1_000_000_000)
				}
				if cerr == nil {
					for _, f := range []string{"cpus", "memory"} {
						if slices.Contains(changed, f) {
							res.Applied = append(res.Applied, f)
						}
					}
				} else {
					m.cfg.Logf("%s: live limit update failed, it will apply at the next start: %v", name, cerr)
				}
			}
		}
		for _, f := range restartFields {
			res.RestartRequired = res.RestartRequired || (slices.Contains(changed, f) && !slices.Contains(res.Applied, f))
		}
	}
	if dryRun || len(changed) == 0 {
		res.Info = &vm.Info{Instance: &next, State: vm.StateUnknown}
		if info, err := m.Get(ctx, name); err == nil {
			info.Instance = &next
			res.Info = info
		}
		return res, nil
	}
	if err := m.store.Save(&next); err != nil {
		return nil, err
	}
	m.cfg.Logf("%s: updated (%s)", name, strings.Join(changed, ", "))
	m.publish(vm.Event{Instance: name, Type: "updated", Detail: strings.Join(changed, ", ")})
	info, _ := m.Get(ctx, name)
	if info == nil {
		info = &vm.Info{Instance: &next, State: vm.StateUnknown}
	}
	res.Info = info
	return res, nil
}

// StartAutostart starts every container instance marked autostart that is not running.
func (m *Manager) StartAutostart(ctx context.Context) {
	all, err := m.store.List()
	if err != nil {
		m.cfg.Logf("autostart: %v", err)
	}
	for _, i := range all {
		if !i.Autostart || i.Kind != instance.KindContainer {
			continue
		}
		if err := m.Start(ctx, i.Name); err != nil && !errors.Is(err, vm.ErrRunning) {
			m.cfg.Logf("autostart %s: %v", i.Name, err)
		}
	}
}

// Logs writes a container's output to stdout and stderr. A container that was never started has none.
func (m *Manager) Logs(ctx context.Context, name string, o podman.LogsOptions, stdout, stderr io.Writer) error {
	if _, err := m.get(name); err != nil {
		return err
	}
	c, err := m.connect(ctx)
	if err != nil {
		return err
	}
	err = c.Logs(ctx, containerName(name), o, stdout, stderr)
	if errors.Is(err, podman.ErrNotFound) {
		return nil
	}
	return err
}

// DialExec opens an agent-protocol connection that runs commands in a running container; it is
// what `bn exec` talks to, like the connection to a guest agent in a VM.
func (m *Manager) DialExec(ctx context.Context, name string) (net.Conn, error) {
	if _, err := m.get(name); err != nil {
		return nil, err
	}
	c, err := m.connect(ctx)
	if err != nil {
		return nil, err
	}
	ct, err := c.Inspect(ctx, containerName(name))
	if errors.Is(err, podman.ErrNotFound) || err == nil && !ct.State.Running {
		return nil, fmt.Errorf("%w: %s", vm.ErrNotRunning, name)
	}
	if err != nil {
		m.down(c)
		return nil, err
	}
	client, server := net.Pipe()
	go c.ServeExec(m.base, ct.ID, agent.NewStreamConn(server))
	return client, nil
}

// Subscribe returns a channel of events and a function that ends the subscription.
func (m *Manager) Subscribe() (<-chan vm.Event, func()) {
	ch := make(chan vm.Event, 64)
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

func (m *Manager) publish(e vm.Event) {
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

// follow turns Podman's container events into bn events until the manager is closed,
// reconnecting if the stream ends.
func (m *Manager) follow(fctx context.Context, c *podman.Client, first subscription, got bool, pending <-chan subscription) {
	if !got {
		select {
		case first = <-pending:
		case <-fctx.Done():
			return
		}
	}
	for fctx.Err() == nil {
		ch, err := first.ch, first.err
		if ch == nil && err == nil { // not the first round: subscribe again
			ch, err = c.Events(fctx, LabelManaged+"=true")
		}
		first = subscription{}
		if err == nil {
			for ev := range ch {
				m.translate(ev)
			}
		}
		select {
		case <-fctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (m *Manager) translate(ev podman.Event) {
	name := ev.Attributes[LabelInstance]
	if name == "" {
		return
	}
	switch ev.Action {
	case "start":
		m.publish(vm.Event{Instance: name, Type: "started"})
	case "died": // Podman's name for the exit of a container
		m.mu.Lock()
		// Podman can deliver this after the next run has started, whose ports must stay open.
		if !ev.At.IsZero() && ev.At.Before(m.started[name]) {
			m.mu.Unlock()
			m.cfg.Logf("%s: ignoring the late exit event of an earlier run", name)
			return
		}
		f := m.fwds[name]
		delete(m.fwds, name)
		_, asked := m.stopping[name]
		delete(m.stopping, name)
		m.mu.Unlock()
		f.Close()
		code := ev.Attributes["containerExitCode"]
		switch {
		case asked:
			m.publish(vm.Event{Instance: name, Type: "stopped", Detail: "stopped"})
		case code == "0" || code == "":
			m.publish(vm.Event{Instance: name, Type: "stopped", Detail: "exited"})
		default:
			m.publish(vm.Event{Instance: name, Type: "crashed", Detail: "exit status " + code})
		}
	}
}

// Stats returns a reading for every container instance. A container Podman does not report (stopped, or the
// Podman down) is listed with its state only.
func (m *Manager) Stats(ctx context.Context) ([]vm.Stat, error) {
	infos, err := m.List(ctx)
	out := make([]vm.Stat, 0, len(infos))
	var c *podman.Client
	if len(infos) > 0 {
		c, _ = m.connect(ctx)
	}
	for _, info := range infos {
		s := vm.Stat{Name: info.Name, Kind: string(instance.KindContainer), State: info.State, CPUs: info.CPUs,
			MemLimit: uint64(info.Memory), IP: info.IP, At: time.Now().UTC()}
		if info.State == vm.StateRunning && c != nil {
			if u, uerr := c.Usage(ctx, containerName(info.Name)); uerr == nil {
				s.CPUNanos, s.MemBytes, s.DiskRead, s.DiskWrite = u.CPUNanos, u.MemBytes, u.DiskRead, u.DiskWrite
				if u.MemLimit > 0 && u.MemLimit < 1<<60 && s.MemLimit == 0 { // Podman reports the host's memory when there is no limit
					s.MemLimit = u.MemLimit
				}
				s.NetRx, s.NetTx, s.NetKnown = u.NetRx, u.NetTx, u.HasNet
			}
			if onBaryonNetwork(info.Spec) && info.PID > 0 {
				// Podman knows nothing of the interface baryon put in its namespace; the host can read it.
				if rx, tx, ok := netDev("/proc", info.PID, "eth0"); ok {
					s.NetRx, s.NetTx, s.NetKnown = rx, tx, true
				}
			}
		}
		out = append(out, s)
	}
	return out, err
}

// netDev reads one interface's byte counters from the network namespace of a process.
func netDev(procDir string, pid int, iface string) (rx, tx uint64, ok bool) {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/net/dev", procDir, pid))
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		name, rest, found := strings.Cut(line, ":")
		if !found || strings.TrimSpace(name) != iface {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			return 0, 0, false
		}
		r, err1 := strconv.ParseUint(f[0], 10, 64)
		t, err2 := strconv.ParseUint(f[8], 10, 64)
		return r, t, err1 == nil && err2 == nil
	}
	return 0, 0, false
}
