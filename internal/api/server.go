// Package api is the daemon's HTTP/JSON API, served on a unix socket.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/htcosta/bunk/internal/agent"
	"github.com/htcosta/bunk/internal/container"
	"github.com/htcosta/bunk/internal/engine"
	"github.com/htcosta/bunk/internal/image"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/network"
	"github.com/htcosta/bunk/internal/vm"
	"github.com/htcosta/bunk/internal/vnc"
)

const (
	maxBody       = 1 << 20
	heartbeatEach = 15 * time.Second
)

// Backend is what the API needs from the instance manager.
type Backend interface {
	Create(ctx context.Context, spec instance.Spec) (*instance.Instance, error)
	Update(ctx context.Context, name string, spec instance.Spec, dryRun bool) (*vm.UpdateResult, error)
	Get(name string) (*vm.Info, error)
	List() ([]*vm.Info, error)
	Stats(ctx context.Context) ([]vm.Stat, error)
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string, force bool) (killed bool, err error)
	Delete(name string) error
	Subscribe() (<-chan vm.Event, func())
	Networks() []network.Status
	Console(name string, history bool) (vm.ConsoleViewer, error)
	DialAgent(ctx context.Context, name string, wait time.Duration) (net.Conn, error)
	Logs(ctx context.Context, name string, o engine.LogsOptions, stdout, stderr io.Writer) error
	DialVNC(ctx context.Context, name string) (net.Conn, error)
	OpenVNCWeb(ctx context.Context, name string, ttl time.Duration) (*vnc.WebSession, error)
	Snapshots(ctx context.Context, name string) ([]vm.Snapshot, error)
	SnapshotCreate(ctx context.Context, name, snap, comment string) (*vm.Snapshot, error)
	SnapshotRestore(ctx context.Context, name, snap string, diskOnly bool) error
	SnapshotDelete(ctx context.Context, name, snap string) error
	AttachISO(ctx context.Context, name, path string) (*vm.Info, error)
	EjectISO(ctx context.Context, name string) (*vm.Info, error)
}

// Server serves the API.
type Server struct {
	Backend   Backend
	Authorize Authorizer // nil allows everyone: only for tests, the socket mode is then the only gate
	Version   string
	Logf      func(format string, args ...any)

	heartbeat time.Duration

	stopOnce sync.Once
	stopCh   chan struct{} // closed when the server begins to shut down
	stopMu   sync.Mutex
}

// stopping returns a channel that is closed when shutdown begins, so long-lived streams can end.
func (s *Server) stopping() <-chan struct{} {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stopCh == nil {
		s.stopCh = make(chan struct{})
	}
	return s.stopCh
}

func (s *Server) beginShutdown() {
	s.stopping()
	s.stopOnce.Do(func() { close(s.stopCh) })
}

// ErrorBody is the JSON body of every error response.
type ErrorBody struct {
	Error string `json:"error"`
}

// StopResult is the response of a stop request.
type StopResult struct {
	Killed bool `json:"killed"`
}

// Handler returns the HTTP handler for the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", s.version)
	mux.HandleFunc("GET /v1/instances", s.list)
	mux.HandleFunc("GET /v1/stats", s.stats)
	mux.HandleFunc("POST /v1/instances", s.create)
	mux.HandleFunc("GET /v1/instances/{name}", s.get)
	mux.HandleFunc("PUT /v1/instances/{name}", s.update)
	mux.HandleFunc("DELETE /v1/instances/{name}", s.delete)
	mux.HandleFunc("POST /v1/instances/{name}/start", s.start)
	mux.HandleFunc("POST /v1/instances/{name}/stop", s.stop)
	mux.HandleFunc("GET /v1/instances/{name}/console", s.console)
	mux.HandleFunc("GET /v1/instances/{name}/exec", s.exec)
	mux.HandleFunc("GET /v1/instances/{name}/logs", s.logs)
	mux.HandleFunc("GET /v1/instances/{name}/vnc", s.vnc)
	mux.HandleFunc("GET /v1/instances/{name}/snapshots", s.snapshots)
	mux.HandleFunc("POST /v1/instances/{name}/snapshots", s.snapshotCreate)
	mux.HandleFunc("POST /v1/instances/{name}/snapshots/{snap}/restore", s.snapshotRestore)
	mux.HandleFunc("DELETE /v1/instances/{name}/snapshots/{snap}", s.snapshotDelete)
	mux.HandleFunc("PUT /v1/instances/{name}/iso", s.attachISO)
	mux.HandleFunc("DELETE /v1/instances/{name}/iso", s.ejectISO)
	mux.HandleFunc("POST /v1/instances/{name}/vnc/web", s.vncWeb)
	mux.HandleFunc("GET /v1/networks", s.networks)
	mux.HandleFunc("GET /v1/events", s.events)
	return s.guard(mux)
}

// Serve serves the API on l until ctx is canceled.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if cred, err := peerCred(c); err == nil {
				return withCred(ctx, cred)
			}
			return ctx
		},
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		s.beginShutdown() // ends the event streams, which would otherwise keep Shutdown waiting
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			srv.Close() // in-flight requests took too long
		}
		return nil
	}
}

func (s *Server) logf(format string, a ...any) {
	if s.Logf != nil {
		s.Logf(format, a...)
	}
}

// guard authorizes the peer before any handler runs and logs who did what.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cred, known := credFrom(r.Context())
		if s.Authorize != nil {
			if !known {
				writeError(w, http.StatusForbidden, errors.New("cannot determine the identity of the caller"))
				return
			}
			if err := s.Authorize(cred); err != nil {
				s.logf("denied %s %s from %s: %v", r.Method, r.URL.Path, cred, err)
				writeError(w, http.StatusForbidden, err)
				return
			}
		}
		if r.Method != http.MethodGet {
			s.logf("%s %s from %s", r.Method, r.URL.Path, cred)
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, ErrorBody{Error: err.Error()})
}

// fail maps a backend error to an HTTP status.
func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, instance.ErrNotFound), errors.Is(err, image.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, instance.ErrExists), errors.Is(err, vm.ErrRunning), errors.Is(err, vm.ErrNotRunning), errors.Is(err, vm.ErrNoAgent), errors.Is(err, vm.ErrNoVNC):
		status = http.StatusConflict
	case errors.Is(err, vm.ErrAgentUnreachable), errors.Is(err, container.ErrNoEngine):
		status = http.StatusServiceUnavailable
	case errors.Is(err, vm.ErrInvalid):
		status = http.StatusBadRequest
	}
	writeError(w, status, err)
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": s.Version})
}

// stats returns one reading of every instance. The counters grow, so a client takes two and divides.
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	all, err := s.Backend.Stats(r.Context())
	if err != nil && len(all) == 0 {
		fail(w, err)
		return
	}
	if all == nil {
		all = []vm.Stat{}
	}
	writeJSON(w, http.StatusOK, all)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	all, err := s.Backend.List()
	if err != nil && len(all) == 0 {
		fail(w, err)
		return
	}
	if err != nil {
		s.logf("list: %v", err) // a corrupt instance must not hide the healthy ones
	}
	writeJSON(w, http.StatusOK, all)
}

// console streams an instance's serial console over a WebSocket: binary messages carry the
// guest's output to the client and the user's keystrokes back. Failures before the upgrade
// (no such instance, not running) are ordinary HTTP errors.
func (s *Server) console(w http.ResponseWriter, r *http.Request) {
	history := true
	if v := r.URL.Query().Get("history"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad history value %q", v))
			return
		}
		history = b
	}
	sess, err := s.Backend.Console(r.PathValue("name"), history)
	if err != nil {
		fail(w, err)
		return
	}
	defer sess.Close()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept has answered
	}
	ws.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	go func() { // keystrokes
		defer cancel()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if _, err := sess.Write(data); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case b, ok := <-sess.Out():
			if !ok {
				ws.Close(websocket.StatusNormalClosure, closeReason(sess.Err()))
				return
			}
			if err := ws.Write(ctx, websocket.MessageBinary, b); err != nil {
				return
			}
		case <-ctx.Done():
			ws.Close(websocket.StatusNormalClosure, "")
			return
		case <-s.stopping():
			ws.Close(websocket.StatusGoingAway, "the daemon is shutting down")
			return
		}
	}
}

// vnc relays a VM's graphical console: the binary messages of the WebSocket are the bytes of the
// RFB protocol, which is what noVNC speaks (as "websockify" does) and what the CLI hands to a
// desktop viewer. Failures before the upgrade are ordinary HTTP errors.
func (s *Server) vnc(w http.ResponseWriter, r *http.Request) {
	conn, err := s.Backend.DialVNC(r.Context(), r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	defer conn.Close()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept has answered
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	nc := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	go func() {
		select {
		case <-s.stopping():
			ws.Close(websocket.StatusGoingAway, "the daemon is shutting down")
			conn.Close()
		case <-ctx.Done():
		}
	}()
	vnc.Bridge(nc, conn)
}

// SnapshotRequest is the body of POST /v1/instances/{name}/snapshots.
type SnapshotRequest struct {
	Name    string `json:"name"`
	Comment string `json:"comment,omitempty"`
}

// RestoreRequest is the body of POST /v1/instances/{name}/snapshots/{snap}/restore.
type RestoreRequest struct {
	DiskOnly bool `json:"disk_only,omitempty"`
}

func (s *Server) snapshots(w http.ResponseWriter, r *http.Request) {
	list, err := s.Backend.Snapshots(r.Context(), r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	if list == nil {
		list = []vm.Snapshot{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) snapshotCreate(w http.ResponseWriter, r *http.Request) {
	var req SnapshotRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("bad request body: %w", err))
		return
	}
	snap, err := s.Backend.SnapshotCreate(r.Context(), r.PathValue("name"), req.Name, req.Comment)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, snap)
}

func (s *Server) snapshotRestore(w http.ResponseWriter, r *http.Request) {
	var req RestoreRequest
	if r.ContentLength != 0 {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad request body: %w", err))
			return
		}
	}
	if err := s.Backend.SnapshotRestore(r.Context(), r.PathValue("name"), r.PathValue("snap"), req.DiskOnly); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) snapshotDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Backend.SnapshotDelete(r.Context(), r.PathValue("name"), r.PathValue("snap")); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ISORequest is the body of PUT /v1/instances/{name}/iso.
type ISORequest struct {
	Path string `json:"path"`
}

// attachISO puts an ISO in a VM's CD-ROM drive.
func (s *Server) attachISO(w http.ResponseWriter, r *http.Request) {
	var req ISORequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("bad request body: %w", err))
		return
	}
	info, err := s.Backend.AttachISO(r.Context(), r.PathValue("name"), req.Path)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// ejectISO takes the ISO out of a VM's CD-ROM drive.
func (s *Server) ejectISO(w http.ResponseWriter, r *http.Request) {
	info, err := s.Backend.EjectISO(r.Context(), r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// vncWeb opens a browser session for a VM's graphical console: the daemon starts a page on a
// loopback port of its own host, protected by a random token, and says where it is. ttl says how
// long it stays open.
func (s *Server) vncWeb(w http.ResponseWriter, r *http.Request) {
	var ttl time.Duration
	if v := r.URL.Query().Get("ttl"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad ttl value %q (a duration such as 15m)", v))
			return
		}
		ttl = d
	}
	sess, err := s.Backend.OpenVNCWeb(r.Context(), r.PathValue("name"), ttl)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

// logs streams a container's output as agent frames (stdout and stderr) in a chunked response:
// a stream of frames needs no upgrade, and an error before the first byte is an ordinary HTTP
// error. With follow=true it runs until the container stops or the client leaves.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	o := engine.LogsOptions{Tail: -1}
	q := r.URL.Query()
	if v := q.Get("follow"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad follow value %q", v))
			return
		}
		o.Follow = b
	}
	if v := q.Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad tail value %q", v))
			return
		}
		o.Tail = n
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-s.stopping():
			cancel()
		case <-ctx.Done():
		}
	}()
	out := &frameStream{w: w, f: w.(http.Flusher)}
	err := s.Backend.Logs(ctx, r.PathValue("name"), o, frameWriter{out, agent.TypeStdout}, frameWriter{out, agent.TypeStderr})
	if err != nil && !out.started() {
		fail(w, err)
		return
	}
	if err != nil {
		s.logf("logs %s: %v", r.PathValue("name"), err)
	}
}

// frameStream writes agent frames to a response, flushing each so followers see output at once.
type frameStream struct {
	mu    sync.Mutex
	w     http.ResponseWriter
	f     http.Flusher
	wrote bool
}

func (f *frameStream) started() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.wrote }

type frameWriter struct {
	s *frameStream
	t byte
}

func (fw frameWriter) Write(p []byte) (int, error) {
	fw.s.mu.Lock()
	defer fw.s.mu.Unlock()
	if !fw.s.wrote {
		fw.s.w.Header().Set("Content-Type", "application/x-bunk-frames")
		fw.s.wrote = true
	}
	n := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > agent.MaxFrame {
			chunk = chunk[:agent.MaxFrame]
		}
		if err := agent.WriteFrame(fw.s.w, agent.Frame{Type: fw.t, Data: chunk}); err != nil {
			return n, err
		}
		n += len(chunk)
		p = p[len(chunk):]
	}
	fw.s.f.Flush()
	return n, nil
}

// maxExecWait bounds how long a client may ask the daemon to wait for a guest's agent.
const maxExecWait = 10 * time.Minute

// exec runs a command inside a guest. The WebSocket carries agent frames (see package agent), one
// per binary message: the client sends a request and its input, the guest agent's answers come
// back. The daemon only passes them on. Failures before the upgrade (no such instance, not
// running, no agent, the agent not answering) are ordinary HTTP errors; "wait" is how long to
// keep trying while the guest boots.
func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 || d > maxExecWait {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad wait value %q (a duration of at most %s)", v, maxExecWait))
			return
		}
		wait = d
	}
	conn, err := s.Backend.DialAgent(r.Context(), r.PathValue("name"), wait)
	if err != nil {
		fail(w, err)
		return
	}
	guest := agent.NewStreamConn(conn)
	defer guest.Close()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept has answered
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	client := agent.NewWSConn(ctx, ws)

	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-s.stopping():
			client.CloseWith(websocket.StatusGoingAway, "the daemon is shutting down")
			guest.Close() // the agent hangs the command up
		case <-stopped:
		}
	}()

	if err := agent.Relay(client, guest); err != nil {
		s.logf("exec %s: %v", r.PathValue("name"), err)
		client.CloseWith(websocket.StatusInternalError, closeReason(err))
		return
	}
	client.Close()
}

// closeReason fits an error into a WebSocket close frame (123 bytes at most).
func closeReason(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

func (s *Server) networks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Backend.Networks())
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	info, err := s.Backend.Get(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// decodeSpec reads a request body that holds one instance spec, strictly.
func decodeSpec(w http.ResponseWriter, r *http.Request) (instance.Spec, bool) {
	var spec instance.Spec
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("bad request body: %w", err))
		return spec, false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeError(w, http.StatusBadRequest, errors.New("bad request body: trailing data"))
		return spec, false
	}
	return spec, true
}

func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	spec, ok := decodeSpec(w, r)
	if !ok {
		return
	}
	dryRun := false
	if v := r.URL.Query().Get("dry_run"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil { // never guess: a mistyped dry run must not change anything
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad dry_run value %q", v))
			return
		}
		dryRun = b
	}
	res, err := s.Backend.Update(r.Context(), r.PathValue("name"), spec, dryRun)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	spec, ok := decodeSpec(w, r)
	if !ok {
		return
	}
	inst, err := s.Backend.Create(r.Context(), spec)
	if err != nil {
		fail(w, err)
		return
	}
	info, err := s.Backend.Get(inst.Name)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	if err := s.Backend.Delete(r.PathValue("name")); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	// Starting must not be cut short when the client disconnects: that would leave a
	// half-started VM. The manager bounds the time itself.
	if err := s.Backend.Start(context.WithoutCancel(r.Context()), name); err != nil {
		fail(w, err)
		return
	}
	info, err := s.Backend.Get(name)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	force := false
	if v := r.URL.Query().Get("force"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("bad force value %q", v))
			return
		}
		force = b
	}
	killed, err := s.Backend.Stop(r.Context(), r.PathValue("name"), force)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StopResult{Killed: killed})
}

// events streams instance events as server-sent events until the client goes away.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("streaming is not supported"))
		return
	}
	ch, cancel := s.Backend.Subscribe()
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	fl.Flush()

	every := s.heartbeat
	if every == 0 {
		every = heartbeatEach
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return
			}
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		case <-s.stopping():
			return
		}
	}
}

// Listen creates the API socket with mode 0660 and, when group is given and exists, owned by
// that group. It refuses to take over a socket that another daemon is serving.
func Listen(path, group string) (net.Listener, error) {
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("another daemon is already listening on %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// The socket is created with the mode it keeps (0660): with the process's own umask it exists for a moment as 0666 &^
	// umask, which is open to everyone when the umask is 0. The umask is process-wide, so it is restored at once.
	old := syscall.Umask(0o117)
	l, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if group != "" {
		if g, err := user.LookupGroup(group); err == nil {
			if gid, err := strconv.Atoi(g.Gid); err == nil {
				// Lchown, so a path swapped for a symlink since is not followed. Only root or a member of the group
				// can do this; for a daemon run by a regular user the socket keeps its own group, which is fine. For
				// root a failure is a real one: the group would not get the access it was promised.
				if err := os.Lchown(path, -1, gid); err != nil && os.Geteuid() == 0 {
					l.Close()
					os.Remove(path)
					return nil, fmt.Errorf("give the group %s the socket %s: %w", group, path, err)
				}
			}
		}
	}
	return l, nil
}
