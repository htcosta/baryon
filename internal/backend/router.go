// Package backend ties the VM manager and the container manager together behind the one
// interface the API serves: every call goes to the manager that owns the instance's kind.
package backend

import (
	"context"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/htcosta/bunk/internal/container"
	"github.com/htcosta/bunk/internal/engine"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/network"
	"github.com/htcosta/bunk/internal/vm"
	"github.com/htcosta/bunk/internal/vnc"
)

// opTimeout bounds calls that have no context of their own (the API's Get, List and Delete).
const opTimeout = 30 * time.Second

// Router implements api.Backend.
type Router struct {
	VMs        *vm.Manager
	Containers *container.Manager
	Store      *instance.Store
	Nets       *network.Networks
	Logf       func(format string, args ...any)
	// KeepVMs leaves running VMs running when Close is called, to be taken over by the next daemon.
	KeepVMs bool

	webOnce sync.Once
	web     *vnc.Web
}

func (r *Router) kind(name string) (instance.Kind, error) {
	inst, err := r.Store.Get(name)
	if err != nil {
		return "", err
	}
	return inst.Kind, nil
}

func opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), opTimeout)
}

func (r *Router) Create(ctx context.Context, spec instance.Spec) (*instance.Instance, error) {
	if spec.Kind == instance.KindContainer {
		return r.Containers.Create(ctx, spec)
	}
	return r.VMs.Create(ctx, spec)
}

func (r *Router) Update(ctx context.Context, name string, spec instance.Spec, dryRun bool) (*vm.UpdateResult, error) {
	k, err := r.kind(name)
	if err != nil {
		return nil, err
	}
	if k == instance.KindContainer {
		return r.Containers.Update(ctx, name, spec, dryRun)
	}
	return r.VMs.Update(ctx, name, spec, dryRun)
}

func (r *Router) Get(name string) (*vm.Info, error) {
	k, err := r.kind(name)
	if err != nil {
		return nil, err
	}
	if k == instance.KindContainer {
		ctx, cancel := opCtx()
		defer cancel()
		return r.Containers.Get(ctx, name)
	}
	return r.VMs.Get(name)
}

// List returns every instance, VMs and containers, ordered by name. A failure to read one
// manager's instances does not hide the other's.
func (r *Router) List() ([]*vm.Info, error) {
	ctx, cancel := opCtx()
	defer cancel()
	vms, err1 := r.VMs.List()
	cts, err2 := r.Containers.List(ctx)
	all := append(vms, cts...)
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	if err1 != nil {
		return all, err1
	}
	return all, err2
}

func (r *Router) Start(ctx context.Context, name string) error {
	k, err := r.kind(name)
	if err != nil {
		return err
	}
	if k == instance.KindContainer {
		return r.Containers.Start(ctx, name)
	}
	return r.VMs.Start(ctx, name)
}

func (r *Router) Stop(ctx context.Context, name string, force bool) (bool, error) {
	k, err := r.kind(name)
	if err != nil {
		return false, err
	}
	if k == instance.KindContainer {
		return r.Containers.Stop(ctx, name, force)
	}
	return r.VMs.Stop(ctx, name, force)
}

func (r *Router) Delete(name string) error {
	k, err := r.kind(name)
	if err != nil {
		return err
	}
	if k == instance.KindContainer {
		ctx, cancel := opCtx()
		defer cancel()
		return r.Containers.Delete(ctx, name)
	}
	return r.VMs.Delete(name)
}

func (r *Router) Networks() []network.Status { return r.Nets.Statuses() }

// Subscribe merges the events of both managers.
func (r *Router) Subscribe() (<-chan vm.Event, func()) {
	a, cancelA := r.VMs.Subscribe()
	b, cancelB := r.Containers.Subscribe()
	out := make(chan vm.Event, 64)
	done := make(chan struct{})
	go func() {
		defer close(out)
		for a != nil || b != nil {
			var e vm.Event
			var ok bool
			select {
			case e, ok = <-a:
				if !ok {
					a = nil
					continue
				}
			case e, ok = <-b:
				if !ok {
					b = nil
					continue
				}
			case <-done:
				return
			}
			select {
			case out <- e:
			default: // a reader that falls behind loses events rather than blocking the managers
			}
		}
	}()
	var once sync.Once
	return out, func() { once.Do(func() { close(done); cancelA(); cancelB() }) }
}

func (r *Router) Console(name string, history bool) (vm.ConsoleViewer, error) {
	k, err := r.kind(name)
	if err != nil {
		return nil, err
	}
	if k == instance.KindContainer {
		return nil, fmt.Errorf("%w: %s is a container and has no serial console (see 'bunk logs')", vm.ErrInvalid, name)
	}
	s, err := r.VMs.Console(name, history)
	if err != nil {
		return nil, err // not a typed nil inside the interface
	}
	return s, nil
}

// DialAgent connects to what runs commands for an instance: the guest agent of a VM, or the
// container engine for a container. Both speak the agent protocol.
func (r *Router) DialAgent(ctx context.Context, name string, wait time.Duration) (net.Conn, error) {
	k, err := r.kind(name)
	if err != nil {
		return nil, err
	}
	if k == instance.KindContainer {
		return r.Containers.DialExec(ctx, name)
	}
	return r.VMs.DialAgent(ctx, name, wait)
}

// DialVNC connects to a VM's graphical console.
func (r *Router) DialVNC(ctx context.Context, name string) (net.Conn, error) {
	k, err := r.kind(name)
	if err != nil {
		return nil, err
	}
	if k == instance.KindContainer {
		return nil, fmt.Errorf("%w: %s is a container and has no graphical console (see 'bunk exec')", vm.ErrInvalid, name)
	}
	return r.VMs.DialVNC(ctx, name)
}

// Snapshots and the commands that follow are for VMs; the VM manager refuses a container, with the reason.
func (r *Router) Snapshots(_ context.Context, name string) ([]vm.Snapshot, error) {
	return r.VMs.Snapshots(name)
}
func (r *Router) SnapshotCreate(ctx context.Context, name, snap, comment string) (*vm.Snapshot, error) {
	return r.VMs.SnapshotCreate(ctx, name, snap, comment)
}
func (r *Router) SnapshotRestore(ctx context.Context, name, snap string, diskOnly bool) error {
	return r.VMs.SnapshotRestore(ctx, name, snap, diskOnly)
}
func (r *Router) SnapshotDelete(ctx context.Context, name, snap string) error {
	return r.VMs.SnapshotDelete(ctx, name, snap)
}

// AttachISO puts an ISO in a VM's CD-ROM drive; the VM manager refuses what has none.
func (r *Router) AttachISO(ctx context.Context, name, path string) (*vm.Info, error) {
	return r.VMs.AttachISO(ctx, name, path)
}

// EjectISO takes the ISO out of a VM's CD-ROM drive.
func (r *Router) EjectISO(ctx context.Context, name string) (*vm.Info, error) {
	return r.VMs.EjectISO(ctx, name)
}

// OpenVNCWeb starts a browser session for a VM's graphical console. The console is reached once
// first, so a VM that is stopped or has no display is an error now and not a blank page later.
func (r *Router) OpenVNCWeb(ctx context.Context, name string, ttl time.Duration) (*vnc.WebSession, error) {
	probe, err := r.DialVNC(ctx, name)
	if err != nil {
		return nil, err
	}
	probe.Close()
	r.webOnce.Do(func() { r.web = &vnc.Web{Dial: r.DialVNC, Logf: r.Logf} })
	sess, err := r.web.Open(name, ttl)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", vm.ErrInvalid, err) // a ttl that is too long, too many sessions
	}
	return sess, nil
}

// Logs writes a container's output. VMs have a console instead.
func (r *Router) Logs(ctx context.Context, name string, o engine.LogsOptions, stdout, stderr io.Writer) error {
	k, err := r.kind(name)
	if err != nil {
		return err
	}
	if k != instance.KindContainer {
		// A VM's log is its serial console: one stream, which goes to stdout.
		return r.VMs.Logs(ctx, name, vm.LogsOptions{Follow: o.Follow, Tail: o.Tail}, stdout)
	}
	return r.Containers.Logs(ctx, name, o, stdout, stderr)
}

// Stats takes a reading of every VM and container. A container engine that cannot be reached leaves the VMs'
// readings and the containers' states, not an error.
func (r *Router) Stats(ctx context.Context) ([]vm.Stat, error) {
	out, err := r.VMs.Stats(ctx)
	cs, cerr := r.Containers.Stats(ctx)
	out = append(out, cs...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if err != nil {
		return out, err
	}
	if len(out) == 0 {
		return out, cerr
	}
	return out, nil
}

// Adopt takes over the VMs an earlier daemon left running, and reports their names. Containers on a bunk
// network are joined to it again, in the background: the engine may be slow to answer.
func (r *Router) Adopt(ctx context.Context) []string {
	go r.Containers.Reattach(ctx)
	return r.VMs.Adopt(ctx)
}

// StartAutostart starts every instance marked autostart.
func (r *Router) StartAutostart(ctx context.Context) {
	go r.Containers.StartAutostart(ctx)
	r.VMs.StartAutostart(ctx)
}

// Close stops the VMs and the containers gracefully, in parallel, or with KeepVMs lets go of them and leaves them
// running for the next daemon.
func (r *Router) Close(ctx context.Context) {
	r.webOnce.Do(func() { r.web = &vnc.Web{} }) // nothing can start one now
	r.web.Close()
	if r.KeepVMs {
		r.VMs.Release()
	} else {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); r.VMs.Close(ctx) }()
		go func() { defer wg.Done(); r.Containers.StopAll(ctx) }()
		wg.Wait()
	}
	r.Containers.Close()
}
