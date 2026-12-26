// Package enginetest is an in-process container engine that speaks the subset of the Docker API
// bunk uses, on a unix socket, for tests. Its exec runs real local processes, so streams, exit
// statuses and the HTTP upgrade behave as they do against a real engine. It cannot say anything
// about how Podman or Docker differ in the details.
package enginetest

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Container is one container of the fake.
type Container struct {
	ID, Name, Image string
	Cmd, Env        []string
	Labels          map[string]string
	NetworkMode     string
	MemoryBytes     int64
	NanoCPUs        int64
	Binds           []string
	Ports           []string          // published ports as "hostip:hostport->containerport/proto", sorted
	Status          string            // created, running, exited
	Anonymous       map[string]string // anonymous volumes the engine made for the image's VOLUME lines: name -> target
	Pid, ExitCode   int
}

type execState struct {
	id        string
	container string
	req       struct {
		Cmd        []string
		Env        []string
		WorkingDir string
		User       string
		Tty        bool
	}
	running  bool
	exitCode int
	pid      int // host pid of the command, as a real engine reports it in the exec's inspect
	resized  [2]int
}

// Engine is the fake. Set the exported fields before starting containers.
type Engine struct {
	Socket string

	eventsDelay time.Duration

	mu         sync.Mutex
	Images     map[string]bool // images the "registry" has: pulling one of these works, others fail
	Local      map[string]bool // images already present
	Containers map[string]*Container
	Calls      []string                                   // "POST /containers/create" ...
	Removals   []string                                   // "bunk-web1 v=true": each container removal, with whether its volumes went too
	Output     func(c *Container) (stdout, stderr string) // what a started container logs
	Fail       func(method, path string) int              // a request it gives a status for fails with it (500, say); nil: none
	NextPID    int
	subs       map[chan []byte]struct{}
	execs      map[string]*execState
	wake       map[string]chan struct{} // closed when a container stops, to end followers
	srv        *http.Server
	n          int
}

// Start runs a fake engine on a unix socket in a temporary directory; it stops with the test.
func Start(t *testing.T) *Engine {
	t.Helper()
	d := t.TempDir()
	if len(d) > 60 {
		var err error
		if d, err = os.MkdirTemp("/dev/shm", "bkeng"); err != nil {
			t.Skip("no short dir for a unix socket")
		}
		t.Cleanup(func() { os.RemoveAll(d) })
	}
	e := &Engine{
		Socket: filepath.Join(d, "engine.sock"), Images: map[string]bool{"alpine:3": true, "busybox": true},
		Local: map[string]bool{}, Containers: map[string]*Container{}, NextPID: 4242,
		subs: map[chan []byte]struct{}{}, execs: map[string]*execState{}, wake: map[string]chan struct{}{},
	}
	e.Output = func(c *Container) (string, string) {
		return "hello from " + c.Name + "\n", "warning from " + c.Name + "\n"
	}
	l, err := net.Listen("unix", e.Socket)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = &http.Server{Handler: http.HandlerFunc(e.serve)}
	go e.srv.Serve(l)
	t.Cleanup(func() { e.srv.Close() })
	return e
}

// SetEventsDelay makes the engine slow to accept an event subscription, as a busy one can be:
// anything that happens in the meantime is not seen by the new subscriber.
func (e *Engine) SetEventsDelay(d time.Duration) {
	e.mu.Lock()
	e.eventsDelay = d
	e.mu.Unlock()
}

// Call reports the recorded calls.
func (e *Engine) CallsSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.Calls...)
}

// Get returns a copy of a container by name or id.
func (e *Engine) Get(nameOrID string) (Container, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.find(nameOrID)
	if c == nil {
		return Container{}, false
	}
	return *c, true
}

// Crash makes a running container exit by itself with a status, as if its process died.
func (e *Engine) Crash(nameOrID string, code int) {
	e.mu.Lock()
	c := e.find(nameOrID)
	if c != nil && c.Status == "running" {
		e.stopLocked(c, code)
	}
	e.mu.Unlock()
}

// Exec returns the size last set on any exec's terminal (rows, cols), for tests.
func (e *Engine) LastResize() (rows, cols int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, x := range e.execs {
		if x.resized != [2]int{} {
			return x.resized[0], x.resized[1]
		}
	}
	return 0, 0
}

// LastExecUser returns the user the most recently created exec asked for, for tests.
func (e *Engine) LastExecUser() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	last := ""
	for _, x := range e.execs {
		if x.id > last {
			last = x.id
		}
	}
	if x := e.execs[last]; x != nil {
		return x.req.User
	}
	return ""
}

func (e *Engine) find(nameOrID string) *Container {
	nameOrID = strings.TrimPrefix(nameOrID, "/")
	for _, c := range e.Containers {
		if c.ID == nameOrID || c.Name == nameOrID || strings.HasPrefix(c.ID, nameOrID) && len(nameOrID) >= 4 {
			return c
		}
	}
	return nil
}

func (e *Engine) event(action string, c *Container) { e.eventAttrs(action, c, nil) }

func (e *Engine) eventAttrs(action string, c *Container, extra map[string]string) {
	attrs := map[string]string{"name": c.Name, "image": c.Image}
	for k, v := range extra {
		attrs[k] = v
	}
	for k, v := range c.Labels {
		attrs[k] = v
	}
	b, _ := json.Marshal(map[string]any{"Type": "container", "Action": action, "Actor": map[string]any{"ID": c.ID, "Attributes": attrs}})
	for ch := range e.subs {
		select {
		case ch <- append(b, '\n'):
		default:
		}
	}
}

func (e *Engine) stopLocked(c *Container, code int) {
	c.Status, c.ExitCode, c.Pid = "exited", code, 0
	if w := e.wake[c.ID]; w != nil {
		close(w)
		delete(e.wake, c.ID)
	}
	e.eventAttrs("die", c, map[string]string{"exitCode": strconv.Itoa(code)})
	e.event("stop", c)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func msg(w http.ResponseWriter, status int, format string, a ...any) {
	reply(w, status, map[string]string{"message": fmt.Sprintf(format, a...)})
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1.41")
	e.mu.Lock()
	e.Calls = append(e.Calls, r.Method+" "+path)
	fail := e.Fail
	e.mu.Unlock()
	if fail != nil {
		if status := fail(r.Method, path); status != 0 {
			msg(w, status, "injected failure for %s %s", r.Method, path)
			return
		}
	}
	switch {
	case path == "/_ping":
		w.Write([]byte("OK"))
	case path == "/version":
		reply(w, 200, map[string]any{"Version": "0.0-fake", "ApiVersion": "1.41", "Platform": map[string]string{"Name": "Fake Engine"}})
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		ref := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		e.mu.Lock()
		ok := e.Local[ref]
		e.mu.Unlock()
		if !ok {
			msg(w, 404, "no such image: %s", ref)
			return
		}
		reply(w, 200, map[string]string{"Id": "sha256:fake"})
	case path == "/images/create" && r.Method == "POST":
		e.pull(w, r)
	case path == "/containers/create" && r.Method == "POST":
		e.create(w, r)
	case path == "/containers/json":
		e.list(w, r)
	case path == "/events":
		e.events(w, r)
	case strings.HasPrefix(path, "/containers/"):
		e.container(w, r, strings.TrimPrefix(path, "/containers/"))
	case strings.HasPrefix(path, "/exec/"):
		e.execAPI(w, r, strings.TrimPrefix(path, "/exec/"))
	default:
		msg(w, 404, "page not found: %s", path)
	}
}

func (e *Engine) pull(w http.ResponseWriter, r *http.Request) {
	name, tag := r.URL.Query().Get("fromImage"), r.URL.Query().Get("tag")
	ref := name
	if tag != "" {
		ref += ":" + tag
	}
	e.mu.Lock()
	ok := e.Images[ref]
	if ok {
		e.Local[ref] = true
	}
	e.mu.Unlock()
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	enc.Encode(map[string]string{"status": "Pulling from " + name, "id": tag})
	if !ok { // the engine reports a failed pull inside a successful response
		enc.Encode(map[string]string{"error": "pull access denied for " + name + ", repository does not exist"})
		return
	}
	enc.Encode(map[string]string{"status": "Download complete", "id": "layer1"})
	enc.Encode(map[string]string{"status": "Status: Downloaded newer image for " + ref})
}

func (e *Engine) create(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Image      string
		Cmd, Env   []string
		Labels     map[string]string
		HostConfig struct {
			NetworkMode  string
			Memory       int64
			NanoCpus     int64
			PortBindings map[string][]struct{ HostIp, HostPort string }
			Binds        []string
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		msg(w, 400, "bad body: %v", err)
		return
	}
	name := r.URL.Query().Get("name")
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.Local[b.Image] {
		msg(w, 404, "No such image: %s", b.Image)
		return
	}
	if e.find(name) != nil {
		msg(w, 409, "Conflict. The container name \"/%s\" is already in use", name)
		return
	}
	e.n++
	raw := make([]byte, 32)
	copy(raw, fmt.Sprintf("fake-container-%04d", e.n))
	c := &Container{ID: hex.EncodeToString(raw), Name: name, Image: b.Image, Cmd: b.Cmd, Env: b.Env, Labels: b.Labels,
		NetworkMode: b.HostConfig.NetworkMode, MemoryBytes: b.HostConfig.Memory, NanoCPUs: b.HostConfig.NanoCpus, Status: "created"}
	for key, binds := range b.HostConfig.PortBindings {
		for _, h := range binds {
			c.Ports = append(c.Ports, fmt.Sprintf("%s:%s->%s", h.HostIp, h.HostPort, key))
		}
	}
	sort.Strings(c.Ports)
	c.Binds = b.HostConfig.Binds
	e.Containers[c.ID] = c
	e.event("create", c)
	reply(w, 201, map[string]any{"Id": c.ID, "Warnings": []string{}})
}

func (e *Engine) list(w http.ResponseWriter, r *http.Request) {
	var f map[string][]string
	json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []map[string]any{}
	for _, c := range e.Containers {
		if !matchLabels(c.Labels, f["label"]) {
			continue
		}
		out = append(out, map[string]any{"Id": c.ID, "Names": []string{"/" + c.Name}, "Image": c.Image, "State": c.Status, "Labels": c.Labels})
	}
	reply(w, 200, out)
}

func matchLabels(have map[string]string, want []string) bool {
	for _, w := range want {
		k, v, hasV := strings.Cut(w, "=")
		if got, ok := have[k]; !ok || hasV && got != v {
			return false
		}
	}
	return true
}

func (e *Engine) events(w http.ResponseWriter, r *http.Request) {
	var f map[string][]string
	json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
	e.mu.Lock()
	d := e.eventsDelay
	e.mu.Unlock()
	time.Sleep(d)
	ch := make(chan []byte, 64)
	e.mu.Lock()
	e.subs[ch] = struct{}{}
	e.mu.Unlock()
	defer func() { e.mu.Lock(); delete(e.subs, ch); e.mu.Unlock() }()
	w.WriteHeader(200)
	w.(http.Flusher).Flush()
	for {
		select {
		case b := <-ch:
			var ev struct {
				Actor struct{ Attributes map[string]string }
			}
			json.Unmarshal(b, &ev)
			if matchLabels(ev.Actor.Attributes, f["label"]) {
				w.Write(b)
				w.(http.Flusher).Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}

func (e *Engine) container(w http.ResponseWriter, r *http.Request, rest string) {
	id, action, _ := strings.Cut(rest, "/")
	e.mu.Lock()
	c := e.find(id)
	if c == nil {
		e.mu.Unlock()
		msg(w, 404, "No such container: %s", id)
		return
	}
	switch {
	case action == "" && r.Method == http.MethodDelete:
		if c.Status == "running" && r.URL.Query().Get("force") != "true" {
			e.mu.Unlock()
			msg(w, 409, "cannot remove a running container")
			return
		}
		if c.Status == "running" {
			e.stopLocked(c, 137)
		}
		e.Removals = append(e.Removals, c.Name+" v="+r.URL.Query().Get("v"))
		delete(e.Containers, c.ID)
		e.event("destroy", c)
		e.mu.Unlock()
		w.WriteHeader(204)
	case action == "json":
		cp := *c
		e.mu.Unlock()
		var mounts []map[string]any
		for name, target := range cp.Anonymous {
			mounts = append(mounts, map[string]any{"Type": "volume", "Name": name, "Destination": target, "RW": true})
		}
		for _, b := range cp.Binds {
			parts := strings.Split(b, ":")
			if len(parts) < 2 {
				continue
			}
			if strings.HasPrefix(parts[0], "/") {
				mounts = append(mounts, map[string]any{"Type": "bind", "Source": parts[0], "Destination": parts[1], "RW": true})
			} else {
				mounts = append(mounts, map[string]any{"Type": "volume", "Name": parts[0], "Destination": parts[1], "RW": true})
			}
		}
		reply(w, 200, map[string]any{
			"Id": cp.ID, "Name": "/" + cp.Name,
			"State":      map[string]any{"Status": cp.Status, "Running": cp.Status == "running", "Pid": cp.Pid, "ExitCode": cp.ExitCode},
			"Config":     map[string]any{"Image": cp.Image, "Labels": cp.Labels},
			"HostConfig": map[string]any{"Memory": cp.MemoryBytes, "NanoCpus": cp.NanoCPUs},
			"Mounts":     mounts,
		})
	case action == "update":
		var b struct {
			Memory   int64
			NanoCpus int64
		}
		json.NewDecoder(r.Body).Decode(&b)
		c.MemoryBytes, c.NanoCPUs = b.Memory, b.NanoCpus
		e.mu.Unlock()
		reply(w, 200, map[string]any{"Warnings": []string{}})
	case action == "stats":
		// What Docker reports for a running container; the counters are fixed so tests can compare them.
		n := c.Pid
		e.mu.Unlock()
		reply(w, 200, map[string]any{
			"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 1_000_000_000 + n}},
			"memory_stats": map[string]any{"usage": 50 << 20, "limit": 256 << 20, "stats": map[string]any{"inactive_file": 10 << 20}},
			"networks":     map[string]any{"eth0": map[string]any{"rx_bytes": 1000, "tx_bytes": 2000}},
			"blkio_stats":  map[string]any{"io_service_bytes_recursive": []map[string]any{{"op": "Read", "value": 4096}, {"op": "Write", "value": 8192}}},
		})
	case action == "start":
		if c.Status == "running" {
			e.mu.Unlock()
			w.WriteHeader(304)
			return
		}
		c.Status, c.Pid, c.ExitCode = "running", e.NextPID, 0
		e.NextPID++
		e.wake[c.ID] = make(chan struct{})
		e.event("start", c)
		e.mu.Unlock()
		w.WriteHeader(204)
	case action == "stop", action == "kill":
		if c.Status != "running" {
			e.mu.Unlock()
			if action == "stop" {
				w.WriteHeader(304)
			} else {
				msg(w, 409, "container is not running")
			}
			return
		}
		code := 0
		if action == "kill" {
			code = 137
		}
		e.stopLocked(c, code)
		e.mu.Unlock()
		w.WriteHeader(204)
	case action == "logs":
		cc := *c
		wake := e.wake[c.ID]
		out, errOut := e.Output(&cc)
		e.mu.Unlock()
		w.WriteHeader(200)
		fw := w.(http.Flusher)
		write := func(stream byte, s string) {
			var h [8]byte
			h[0] = stream
			binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
			w.Write(h[:])
			w.Write([]byte(s))
		}
		if cc.Status != "created" {
			write(1, out)
			write(2, errOut)
		}
		fw.Flush()
		if r.URL.Query().Get("follow") == "true" && wake != nil {
			select {
			case <-wake:
			case <-r.Context().Done():
			}
		}
	case action == "exec" && r.Method == http.MethodPost:
		if c.Status != "running" {
			e.mu.Unlock()
			msg(w, 409, "container %s is not running", c.Name)
			return
		}
		x := &execState{container: c.ID}
		e.n++
		x.id = fmt.Sprintf("exec%04d", e.n)
		e.execs[x.id] = x
		e.mu.Unlock()
		var b struct {
			Cmd, Env   []string
			WorkingDir string
			User       string
			Tty        bool
		}
		json.NewDecoder(r.Body).Decode(&b)
		x.req.Cmd, x.req.Env, x.req.WorkingDir, x.req.User, x.req.Tty = b.Cmd, b.Env, b.WorkingDir, b.User, b.Tty
		reply(w, 201, map[string]string{"Id": x.id})
	default:
		e.mu.Unlock()
		msg(w, 404, "unknown container endpoint %s", rest)
	}
}

func (e *Engine) execAPI(w http.ResponseWriter, r *http.Request, rest string) {
	id, action, _ := strings.Cut(rest, "/")
	e.mu.Lock()
	x := e.execs[id]
	e.mu.Unlock()
	if x == nil {
		msg(w, 404, "no such exec instance: %s", id)
		return
	}
	switch action {
	case "json":
		e.mu.Lock()
		running, code := x.running, x.exitCode
		e.mu.Unlock()
		pid := x.pid
		reply(w, 200, map[string]any{"Running": running, "ExitCode": code, "Pid": pid})
	case "resize":
		rows, _ := strconv.Atoi(r.URL.Query().Get("h"))
		cols, _ := strconv.Atoi(r.URL.Query().Get("w"))
		e.mu.Lock()
		x.resized = [2]int{rows, cols}
		e.mu.Unlock()
		w.WriteHeader(200)
	case "start":
		io.Copy(io.Discard, r.Body) // a real engine reads the request before it takes over the connection
		e.runExec(w, x)
	default:
		msg(w, 404, "unknown exec endpoint %s", action)
	}
}

// runExec hijacks the connection and runs the command locally, relaying its streams.
func (e *Engine) runExec(w http.ResponseWriter, x *execState) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		msg(w, 500, "no hijack")
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	cmd := exec.Command(x.req.Cmd[0], x.req.Cmd[1:]...)
	cmd.Env = append(os.Environ(), x.req.Env...)
	if x.req.WorkingDir != "" {
		cmd.Dir = x.req.WorkingDir
	}
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(conn, "HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\n\r\n")
		json.NewEncoder(conn).Encode(map[string]string{"message": "OCI runtime exec failed: " + err.Error()})
		return
	}
	e.mu.Lock()
	x.running, x.pid = true, cmd.Process.Pid
	e.mu.Unlock()
	fmt.Fprintf(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")

	go func() { // input until the client half-closes
		io.Copy(stdin, brw.Reader)
		stdin.Close()
	}()
	var mu sync.Mutex
	var wg sync.WaitGroup
	pump := func(r io.Reader, stream byte) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				mu.Lock()
				if x.req.Tty {
					conn.Write(buf[:n])
				} else {
					var h [8]byte
					h[0] = stream
					binary.BigEndian.PutUint32(h[4:], uint32(n))
					conn.Write(append(h[:], buf[:n]...))
				}
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}
	wg.Add(2)
	go pump(stdout, 1)
	go pump(stderr, 2)
	wg.Wait()
	err = cmd.Wait()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal()) // what the runtimes report for a killed process
		}
	}
	e.mu.Lock()
	x.running, x.exitCode = false, code
	e.mu.Unlock()
}

// SetAnonymousVolume gives a container a volume the engine made for the image, as `docker run` does for a VOLUME line.
func (e *Engine) SetAnonymousVolume(nameOrID, volume, target string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.find(nameOrID); c != nil {
		if c.Anonymous == nil {
			c.Anonymous = map[string]string{}
		}
		c.Anonymous[volume] = target
	}
}
