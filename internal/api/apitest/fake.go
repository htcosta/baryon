// Package apitest has an in-memory api.Backend for tests of the API and the client.
package apitest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/htcosta/bunk/internal/agent"
	"github.com/htcosta/bunk/internal/engine"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/network"
	"github.com/htcosta/bunk/internal/vm"
	"github.com/htcosta/bunk/internal/vnc"
)

// Backend keeps instances in memory and records the calls it receives.
type Backend struct {
	mu         sync.Mutex
	statsReads int
	snaps      map[string][]vm.Snapshot
	instances  map[string]*vm.Info
	subs       map[chan vm.Event]struct{}
	Calls      []string // "Create web1", "Stop web1 force=true", ...
	KillOnStop bool     // report that Stop had to kill the guest
	StartErr   error    // make Start fail with this error

	LogsErr  error  // make Logs fail with this error, once the instance checks pass
	LogsText string // when set, what Logs writes to stdout instead of its usual line
	AgentErr error  // make DialAgent fail with this error, once the instance checks pass

	NetStatus []network.Status // what Networks reports
	sessions  []*fakeSession
	inMu      sync.Mutex      // guards input; separate from mu so sessions can record while Stop holds mu
	input     strings.Builder // everything any console session was sent
}

func New() *Backend {
	return &Backend{instances: map[string]*vm.Info{}, subs: map[chan vm.Event]struct{}{}}
}

func (b *Backend) call(format string, a ...any) { b.Calls = append(b.Calls, fmt.Sprintf(format, a...)) }

// CallsSnapshot returns a copy of the recorded calls.
func (b *Backend) CallsSnapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.Calls...)
}

func (b *Backend) Create(_ context.Context, spec instance.Spec) (*instance.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("Create %s", spec.Name)
	spec = spec.WithDefaults()
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", vm.ErrInvalid, err)
	}
	if _, ok := b.instances[spec.Name]; ok {
		return nil, fmt.Errorf("%w: %s", instance.ErrExists, spec.Name)
	}
	inst := &instance.Instance{Spec: spec, MAC: "52:54:00:00:00:01", CreatedAt: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	b.instances[spec.Name] = &vm.Info{Instance: inst, State: vm.StateStopped}
	return inst, nil
}

func (b *Backend) Get(name string) (*vm.Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	i, ok := b.instances[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	c := *i
	return &c, nil
}

// SetIP gives an instance the address a bunk network would have leased it.
func (b *Backend) SetIP(name, ip string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i, ok := b.instances[name]; ok {
		i.IP = ip
	}
}

// Stats reports every instance with a reading that grows by 1 second of CPU and 1 MiB of disk and network
// each time it is taken, so a test can check a rate.
func (b *Backend) Stats(_ context.Context) ([]vm.Stat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.statsReads++
	n := uint64(b.statsReads)
	out := []vm.Stat{}
	for _, i := range b.instances {
		s := vm.Stat{Name: i.Name, Kind: string(i.Kind), State: i.State, CPUs: i.CPUs, MemLimit: uint64(i.Memory), At: time.Date(2026, 12, 10, 12, 0, int(n), 0, time.UTC)}
		if i.State == vm.StateRunning {
			s.CPUNanos, s.MemBytes = n*1_000_000_000, 200<<20
			s.DiskRead, s.DiskWrite, s.NetRx, s.NetTx, s.NetKnown = n<<20, n<<20, n<<20, n<<20, true
		}
		out = append(out, s)
	}
	return out, nil
}

func (b *Backend) List() ([]*vm.Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []*vm.Info{}
	for _, i := range b.instances {
		c := *i
		out = append(out, &c)
	}
	return out, nil
}

func (b *Backend) Start(_ context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("Start %s", name)
	if b.StartErr != nil {
		return b.StartErr
	}
	i, ok := b.instances[name]
	if !ok {
		return fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	if i.State == vm.StateRunning {
		return fmt.Errorf("%w: %s", vm.ErrRunning, name)
	}
	i.State, i.PID = vm.StateRunning, 4242
	b.publishLocked(vm.Event{Instance: name, Type: "started"})
	return nil
}

func (b *Backend) Stop(_ context.Context, name string, force bool) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("Stop %s force=%t", name, force)
	i, ok := b.instances[name]
	if !ok {
		return false, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	if i.State != vm.StateRunning {
		return false, fmt.Errorf("%w: %s", vm.ErrNotRunning, name)
	}
	i.State, i.PID = vm.StateStopped, 0
	for _, s := range b.sessions {
		s.end(vm.ErrConsoleClosed)
	}
	b.publishLocked(vm.Event{Instance: name, Type: "stopped"})
	return b.KillOnStop || force, nil
}

func (b *Backend) Delete(name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("Delete %s", name)
	i, ok := b.instances[name]
	if !ok {
		return fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	if i.State == vm.StateRunning {
		return fmt.Errorf("%w: stop %s first", vm.ErrRunning, name)
	}
	delete(b.instances, name)
	return nil
}

// Update applies the mutable fields and reports which changed, like vm.Manager.Update.
func (b *Backend) Update(_ context.Context, name string, spec instance.Spec, dryRun bool) (*vm.UpdateResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("Update %s dry=%v", name, dryRun)
	i, ok := b.instances[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	spec = spec.WithDefaults()
	if spec.Image != i.Image || spec.ISO != i.ISO || spec.Kind != i.Kind {
		return nil, fmt.Errorf("%w: %s cannot be changed on an existing instance: delete and recreate it", vm.ErrInvalid, name)
	}
	next := *i.Instance
	next.CPUs, next.Memory, next.Autostart, next.CloudInit = spec.CPUs, spec.Memory, spec.Autostart, spec.CloudInit
	next.Disks, next.NICs = spec.Disks, spec.NICs
	if err := next.Spec.Validate(); err != nil { // as the real backend does
		return nil, fmt.Errorf("%w: %v", vm.ErrInvalid, err)
	}
	if spec.Network != "" {
		next.Network = spec.Network
	}
	res := &vm.UpdateResult{DryRun: dryRun}
	for field, differs := range map[string]bool{
		"cpus": next.CPUs != i.CPUs, "memory": next.Memory != i.Memory, "autostart": next.Autostart != i.Autostart,
		"network": next.Network != i.Network, "cloud_init": !reflect.DeepEqual(next.CloudInit, i.CloudInit),
		"disks": !slices.Equal(next.Disks, i.Disks), "nics": !slices.Equal(next.NICs, i.NICs),
	} {
		if differs {
			res.Changed = append(res.Changed, field)
		}
	}
	sort.Strings(res.Changed)
	info := &vm.Info{Instance: &next, State: i.State}
	if !dryRun && len(res.Changed) > 0 {
		b.instances[name] = info
	}
	res.Info = info
	res.RestartRequired = i.State == vm.StateRunning && (slices.Contains(res.Changed, "cpus") || slices.Contains(res.Changed, "memory") || slices.Contains(res.Changed, "cloud_init"))
	return res, nil
}

func (b *Backend) Networks() []network.Status { return b.NetStatus }

func (b *Backend) Subscribe() (<-chan vm.Event, func()) {
	ch := make(chan vm.Event, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
	}
}

// Publish sends an event to every subscriber.
func (b *Backend) Publish(e vm.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.publishLocked(e)
}

func (b *Backend) publishLocked(e vm.Event) {
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// Subscribers reports how many event streams are open.
func (b *Backend) Subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// Console attaches to a fake serial console of a running instance: it prints a banner and echoes
// what it is sent as "echo: ...". Stopping the instance ends every open session.
func (b *Backend) Console(name string, history bool) (vm.ConsoleViewer, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("Console %s history=%v", name, history)
	i, ok := b.instances[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	if i.State != vm.StateRunning {
		return nil, fmt.Errorf("%w: %s", vm.ErrNotRunning, name)
	}
	s := &fakeSession{out: make(chan []byte, 64), done: make(chan struct{}), backend: b}
	if history {
		s.out <- []byte("fake console history\r\n")
	}
	b.sessions = append(b.sessions, s)
	return s, nil
}

// DialAgent connects to a fake guest agent: a real agent.Server running commands on this machine,
// so exec can be tested end to end up to the guest. Like the real thing it refuses instances that
// are unknown, stopped, or created without an agent.
func (b *Backend) DialAgent(_ context.Context, name string, wait time.Duration) (net.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("DialAgent %s wait=%s", name, wait)
	i, ok := b.instances[name]
	switch {
	case !ok:
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	case i.State != vm.StateRunning:
		return nil, fmt.Errorf("%w: %s", vm.ErrNotRunning, name)
	case !i.Agent:
		return nil, fmt.Errorf("%w: %s was created without agent: true", vm.ErrNoAgent, name)
	case b.AgentErr != nil:
		return nil, b.AgentErr
	}
	c1, c2 := net.Pipe()
	go (&agent.Server{}).ServeConn(agent.NewStreamConn(c2))
	return c1, nil
}

// FakeRFB is what a fake graphical console says first: the RFB protocol version banner.
const FakeRFB = "RFB 003.008\n"

// DialVNC connects to a fake graphical console: it sends the RFB banner and then echoes what it is
// sent. Like the real thing it refuses instances that are unknown, stopped, or without vnc.
func (b *Backend) DialVNC(_ context.Context, name string) (net.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("DialVNC %s", name)
	i, ok := b.instances[name]
	switch {
	case !ok:
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	case i.State != vm.StateRunning:
		return nil, fmt.Errorf("%w: %s", vm.ErrNotRunning, name)
	case !i.VNC:
		return nil, fmt.Errorf("%w: %s was created without vnc: true", vm.ErrNoVNC, name)
	}
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		if _, err := c2.Write([]byte(FakeRFB)); err != nil {
			return
		}
		io.Copy(c2, c2)
	}()
	return c1, nil
}

// Snapshots keeps a list per fake instance, in memory.
func (b *Backend) Snapshots(_ context.Context, name string) ([]vm.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.instances[name]; !ok {
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	return append([]vm.Snapshot(nil), b.snaps[name]...), nil
}

func (b *Backend) SnapshotCreate(_ context.Context, name, snap, comment string) (*vm.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("SnapshotCreate %s %s", name, snap)
	i, ok := b.instances[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	}
	for _, s := range b.snaps[name] {
		if s.Name == snap {
			return nil, fmt.Errorf("%w: %s already has a snapshot called %q", instance.ErrExists, name, snap)
		}
	}
	rec := vm.Snapshot{Name: snap, Comment: comment, Memory: i.State == vm.StateRunning, Disks: []string{"disk0"}, Created: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	if b.snaps == nil {
		b.snaps = map[string][]vm.Snapshot{}
	}
	b.snaps[name] = append(b.snaps[name], rec)
	return &rec, nil
}

func (b *Backend) SnapshotRestore(_ context.Context, name, snap string, diskOnly bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("SnapshotRestore %s %s disk_only=%v", name, snap, diskOnly)
	for _, s := range b.snaps[name] {
		if s.Name == snap {
			return nil
		}
	}
	return fmt.Errorf("%w: %s has no snapshot called %q", instance.ErrNotFound, name, snap)
}

func (b *Backend) SnapshotDelete(_ context.Context, name, snap string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("SnapshotDelete %s %s", name, snap)
	for k, s := range b.snaps[name] {
		if s.Name == snap {
			b.snaps[name] = append(b.snaps[name][:k], b.snaps[name][k+1:]...)
			return nil
		}
	}
	return fmt.Errorf("%w: %s has no snapshot called %q", instance.ErrNotFound, name, snap)
}

// AttachISO records an ISO on a fake VM (a stopped one too), like the real one.
func (b *Backend) AttachISO(_ context.Context, name, path string) (*vm.Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("AttachISO %s %s", name, path)
	i, ok := b.instances[name]
	switch {
	case !ok:
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	case i.Kind != instance.KindVM:
		return nil, fmt.Errorf("%w: %s is a %s and has no CD-ROM drive", vm.ErrInvalid, name, i.Kind)
	case !strings.HasPrefix(path, "/"):
		return nil, fmt.Errorf("%w: the ISO path must be absolute, got %q", vm.ErrInvalid, path)
	}
	i.Media, i.ISOAttached = path, false
	cp := *i
	return &cp, nil
}

// EjectISO empties a fake VM's drive.
func (b *Backend) EjectISO(_ context.Context, name string) (*vm.Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.call("EjectISO %s", name)
	i, ok := b.instances[name]
	switch {
	case !ok:
		return nil, fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	case i.Media == "" && !i.ISOAttached:
		return nil, fmt.Errorf("%w: %s has no ISO attached", vm.ErrInvalid, name)
	}
	i.Media, i.ISOAttached = "", false
	cp := *i
	return &cp, nil
}

// FakeWebURL is what a fake browser session points at.
const FakeWebURL = "http://127.0.0.1:1/?token=fake"

// OpenVNCWeb answers like the real one for what it checks (unknown, stopped, no display) and
// returns a made-up session.
func (b *Backend) OpenVNCWeb(ctx context.Context, name string, ttl time.Duration) (*vnc.WebSession, error) {
	conn, err := b.DialVNC(ctx, name)
	if err != nil {
		return nil, err
	}
	conn.Close()
	b.mu.Lock()
	b.call("OpenVNCWeb %s ttl=%s", name, ttl)
	b.mu.Unlock()
	if ttl == 0 {
		ttl = vnc.DefaultWebTTL
	}
	return &vnc.WebSession{URL: FakeWebURL, Expires: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Add(ttl)}, nil
}

// Logs writes a fake container's output; with follow it then waits for the caller to leave.
func (b *Backend) Logs(ctx context.Context, name string, o engine.LogsOptions, stdout, stderr io.Writer) error {
	b.mu.Lock()
	b.call("Logs %s follow=%v tail=%d", name, o.Follow, o.Tail)
	i, ok := b.instances[name]
	b.mu.Unlock()
	switch {
	case !ok:
		return fmt.Errorf("%w: %s", instance.ErrNotFound, name)
	case i.Kind != instance.KindContainer:
		return fmt.Errorf("%w: %s is a VM and has no logs (see 'bunk console')", vm.ErrInvalid, name)
	case b.LogsErr != nil:
		return b.LogsErr
	}
	if b.LogsText != "" {
		io.WriteString(stdout, b.LogsText)
		return nil
	}
	fmt.Fprintf(stdout, "log line from %s\n", name)
	fmt.Fprintf(stderr, "error line from %s\n", name)
	if o.Follow {
		<-ctx.Done()
	}
	return nil
}

// ConsoleInput returns everything console sessions have sent to the fake guests.
func (b *Backend) ConsoleInput() string {
	b.inMu.Lock()
	defer b.inMu.Unlock()
	return b.input.String()
}

type fakeSession struct {
	backend *Backend
	mu      sync.Mutex
	out     chan []byte
	done    chan struct{}
	closed  bool
	err     error
}

func (s *fakeSession) Out() <-chan []byte { return s.out }
func (s *fakeSession) Err() error         { s.mu.Lock(); defer s.mu.Unlock(); return s.err }

func (s *fakeSession) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("session closed")
	}
	s.out <- append([]byte("echo: "), p...)
	s.backend.inMu.Lock()
	s.backend.input.Write(p)
	s.backend.inMu.Unlock()
	return len(p), nil
}

func (s *fakeSession) Close() { s.end(nil) }

func (s *fakeSession) end(why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed, s.err = true, why
		close(s.out)
	}
}
