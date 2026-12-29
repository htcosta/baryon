// Package podmantest is an in-process Podman that speaks the subset of Podman's native (libpod) API
// baryon uses, on a unix socket, for tests: the paths, bodies and answers of Podman 6.2 as docs/podman-api.md
// lists them, from its source. It answers nothing outside /libpod, so a call that strays to the Docker-compatible
// endpoints fails. Its exec runs real local processes, so streams, exit
// statuses and the HTTP upgrade behave as they do against a real Podman. It cannot say anything
// about how Podman differs in the details.
package podmantest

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
	Anonymous       map[string]string // anonymous volumes Podman made for the image's VOLUME lines: name -> target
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
	pid      int // host pid of the command, as a real Podman reports it in the exec's inspect
	resized  [2]int
}

// Server is the fake. Set the exported fields before starting containers.
type Server struct {
	Socket string
	// LibpodVersion is what the ping header Libpod-API-Version says; empty answers like a Docker, with no such header.
	LibpodVersion string

	eventsDelay time.Duration
	holding     bool // "died" events are kept in held
	held        [][]byte

	mu         sync.Mutex
	Images     map[string]bool // images the "registry" has: pulling one of these works, others fail
	Local      map[string]bool // images already present
	Containers map[string]*Container
	Calls      []string                                   // "POST /containers/create" ...
	Pulls      []string                                   // "alpine:3 policy=missing": each pull, with what the request asked
	Removals   []string                                   // "baryon-web1 v=true": each container removal, with whether its volumes went too
	Output     func(c *Container) (stdout, stderr string) // what a started container logs
	Fail       func(method, path string) int              // a request it gives a status for fails with it (500, say); nil: none
	NextPID    int
	subs       map[chan []byte]struct{}
	execs      map[string]*execState
	wake       map[string]chan struct{} // closed when a container stops, to end followers
	srv        *http.Server
	n          int
}

// Start runs a fake Podman on a unix socket in a temporary directory; it stops with the test.
func Start(t *testing.T) *Server {
	t.Helper()
	d := t.TempDir()
	if len(d) > 60 {
		var err error
		if d, err = os.MkdirTemp("/dev/shm", "bneng"); err != nil {
			t.Skip("no short dir for a unix socket")
		}
		t.Cleanup(func() { os.RemoveAll(d) })
	}
	e := &Server{
		Socket: filepath.Join(d, "podman.sock"), LibpodVersion: "6.2.1", Images: map[string]bool{"alpine:3": true, "busybox": true},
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

// SetEventsDelay makes Podman slow to accept an event subscription, as a busy one can be:
// anything that happens in the meantime is not seen by the new subscriber.
func (e *Server) SetEventsDelay(d time.Duration) {
	e.mu.Lock()
	e.eventsDelay = d
	e.mu.Unlock()
}

// HoldExits keeps back the "died" events until the returned function is called, as a Podman that delivers them late does.
func (e *Server) HoldExits() (release func()) {
	e.mu.Lock()
	e.holding = true
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.holding = false
		for _, b := range e.held {
			e.send(b)
		}
		e.held = nil
	}
}

// Call reports the recorded calls.
func (e *Server) CallsSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.Calls...)
}

// Get returns a copy of a container by name or id.
func (e *Server) Get(nameOrID string) (Container, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.find(nameOrID)
	if c == nil {
		return Container{}, false
	}
	return *c, true
}

// Crash makes a running container exit by itself with a status, as if its process died.
func (e *Server) Crash(nameOrID string, code int) {
	e.mu.Lock()
	c := e.find(nameOrID)
	if c != nil && c.Status == "running" {
		e.stopLocked(c, code)
	}
	e.mu.Unlock()
}

// Exec returns the size last set on any exec's terminal (rows, cols), for tests.
func (e *Server) LastResize() (rows, cols int) {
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
func (e *Server) LastExecUser() string {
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

func (e *Server) find(nameOrID string) *Container {
	nameOrID = strings.TrimPrefix(nameOrID, "/")
	for _, c := range e.Containers {
		if c.ID == nameOrID || c.Name == nameOrID || strings.HasPrefix(c.ID, nameOrID) && len(nameOrID) >= 4 {
			return c
		}
	}
	return nil
}

func (e *Server) event(action string, c *Container) { e.eventAttrs(action, c, nil) }

func (e *Server) eventAttrs(action string, c *Container, extra map[string]string) {
	attrs := map[string]string{"name": c.Name, "image": c.Image}
	for k, v := range extra {
		attrs[k] = v
	}
	for k, v := range c.Labels {
		attrs[k] = v
	}
	b, _ := json.Marshal(map[string]any{"Type": "container", "Action": action, "Actor": map[string]any{"ID": c.ID, "Attributes": attrs},
		"timeNano": time.Now().UnixNano()})
	if e.holding && action == "died" {
		e.held = append(e.held, append(b, '\n'))
		return
	}
	e.send(append(b, '\n'))
}

func (e *Server) send(b []byte) {
	for ch := range e.subs {
		select {
		case ch <- b:
		default:
		}
	}
}

func (e *Server) stopLocked(c *Container, code int) {
	c.Status, c.ExitCode, c.Pid = "exited", code, 0
	if w := e.wake[c.ID]; w != nil {
		close(w)
		delete(e.wake, c.ID)
	}
	e.eventAttrs("died", c, map[string]string{"containerExitCode": strconv.Itoa(code)})
	e.event("stop", c)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

// msg answers with Podman's error model: {"cause", "message", "response"}.
func msg(w http.ResponseWriter, status int, format string, a ...any) {
	m := fmt.Sprintf(format, a...)
	reply(w, status, map[string]any{"cause": m, "message": m, "response": status})
}

func (e *Server) serve(w http.ResponseWriter, r *http.Request) {
	// Podman's libpod routes exist only with a version in the path (/v6.2.0/libpod/...), except the ping.
	raw := r.URL.Path
	if strings.HasPrefix(raw, "/v") {
		if i := strings.Index(raw[1:], "/"); i > 0 {
			raw = raw[1+i:]
		}
	} else if raw != "/libpod/_ping" {
		http.NotFound(w, r) // what Podman answers for a route that is not there: plain text
		return
	}
	path, ok := strings.CutPrefix(raw, "/libpod")
	if !ok {
		msg(w, 404, "page not found: %s (baryon must use the libpod API)", r.URL.Path)
		return
	}
	e.mu.Lock()
	e.Calls = append(e.Calls, r.Method+" "+path)
	fail := e.Fail
	version := e.LibpodVersion
	e.mu.Unlock()
	if fail != nil {
		if status := fail(r.Method, path); status != 0 {
			msg(w, status, "injected failure for %s %s", r.Method, path)
			return
		}
	}
	switch {
	case path == "/_ping":
		if version != "" {
			w.Header().Set("Libpod-API-Version", version)
		}
		w.Header().Set("API-Version", "1.44")
		w.Write([]byte("OK"))
	case path == "/version":
		v := version
		if v == "" {
			v = "27.0"
		}
		reply(w, 200, map[string]any{"Version": v, "ApiVersion": "1.44", "Platform": map[string]string{"Name": "linux/amd64/fedora-45"},
			"Components": []map[string]string{{"Name": "Podman Engine", "Version": v}}})
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/exists"):
		ref := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/exists")
		e.mu.Lock()
		ok := e.Local[ref]
		e.mu.Unlock()
		if !ok {
			msg(w, 404, "no such image: %s", ref)
			return
		}
		w.WriteHeader(204)
	case path == "/images/pull" && r.Method == "POST":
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

// pull answers POST /libpod/images/pull?reference=REF&policy=...: with quiet one report, else a stream of reports. A failed pull is an
// HTTP error.
func (e *Server) pull(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ref := q.Get("reference")
	if ref == "" {
		msg(w, 400, "reference parameter cannot be empty")
		return
	}
	policy := q.Get("policy")
	if policy == "" {
		policy = "always" // Podman's default, which is why baryon always says what it wants
	}
	e.mu.Lock()
	e.Pulls = append(e.Pulls, ref+" policy="+policy)
	have := e.Local[ref]
	ok := e.Images[ref]
	if ok && !(have && policy == "missing") {
		e.Local[ref] = true
	}
	e.mu.Unlock()
	if !ok && !have {
		msg(w, 404, "initializing source docker://%s: reading manifest: requested access to the resource is denied", ref)
		return
	}
	id := "sha256:fake" + hex.EncodeToString([]byte(ref))
	if q.Get("quiet") == "true" {
		reply(w, 200, map[string]any{"images": []string{id}, "id": id})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	enc.Encode(map[string]any{"stream": "Trying to pull " + ref + "...\n"})
	enc.Encode(map[string]any{"stream": "Getting image source signatures\n"})
	enc.Encode(map[string]any{"images": []string{id}, "id": id})
}

// create answers POST /libpod/containers/create, whose body is Podman's SpecGenerator.
func (e *Server) create(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Name    string            `json:"name"`
		Image   string            `json:"image"`
		Command []string          `json:"command"`
		Env     map[string]string `json:"env"`
		Labels  map[string]string `json:"labels"`
		NetNS   struct {
			NSMode string `json:"nsmode"`
		} `json:"netns"`
		PortMappings []struct {
			HostIP        string `json:"host_ip"`
			HostPort      uint16 `json:"host_port"`
			ContainerPort uint16 `json:"container_port"`
			Protocol      string `json:"protocol"`
		} `json:"portmappings"`
		Mounts []struct {
			Destination string   `json:"destination"`
			Type        string   `json:"type"`
			Source      string   `json:"source"`
			Options     []string `json:"options"`
		} `json:"mounts"`
		Volumes []struct {
			Name    string   `json:"Name"`
			Dest    string   `json:"Dest"`
			Options []string `json:"Options"`
		} `json:"volumes"`
		ResourceLimits struct {
			Memory struct {
				Limit *int64 `json:"limit"`
			} `json:"memory"`
			CPU struct {
				Quota  *int64  `json:"quota"`
				Period *uint64 `json:"period"`
			} `json:"cpu"`
		} `json:"resource_limits"`
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&b); err != nil {
		msg(w, 400, "bad body: %v", err)
		return
	}
	name := b.Name
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.Local[b.Image] {
		msg(w, 404, "no such image: %s", b.Image)
		return
	}
	if e.find(name) != nil {
		msg(w, 500, "creating container storage: the container name \"%s\" is already in use by %s. You have to remove that container to be able to reuse that name: that name is already in use", name, e.find(name).ID)
		return
	}
	e.n++
	raw := make([]byte, 32)
	copy(raw, fmt.Sprintf("fake-container-%04d", e.n))
	c := &Container{ID: hex.EncodeToString(raw), Name: name, Image: b.Image, Cmd: b.Command, Labels: b.Labels, Status: "created"}
	if b.NetNS.NSMode == "none" {
		c.NetworkMode = "none"
	}
	for k, v := range b.Env {
		c.Env = append(c.Env, k+"="+v)
	}
	sort.Strings(c.Env)
	if l := b.ResourceLimits.Memory.Limit; l != nil {
		c.MemoryBytes = *l
	}
	if q, p := b.ResourceLimits.CPU.Quota, b.ResourceLimits.CPU.Period; q != nil && p != nil && *p > 0 {
		c.NanoCPUs = *q * 1_000_000_000 / int64(*p)
	}
	for _, p := range b.PortMappings {
		c.Ports = append(c.Ports, fmt.Sprintf("%s:%d->%d/%s", p.HostIP, p.HostPort, p.ContainerPort, p.Protocol))
	}
	sort.Strings(c.Ports)
	for _, m := range b.Mounts {
		c.Binds = append(c.Binds, bindString(m.Source, m.Destination, m.Options))
	}
	for _, v := range b.Volumes {
		c.Binds = append(c.Binds, bindString(v.Name, v.Dest, v.Options))
	}
	e.Containers[c.ID] = c
	e.event("create", c)
	reply(w, 201, map[string]any{"Id": c.ID, "Warnings": []string{}})
}

// bindString is how the fake keeps a mount for tests: SOURCE:TARGET[:options], without the options Podman adds itself.
func bindString(source, dest string, opts []string) string {
	var keep []string
	for _, o := range opts {
		if o != "rbind" && o != "rprivate" {
			keep = append(keep, o)
		}
	}
	s := source + ":" + dest
	if len(keep) > 0 {
		s += ":" + strings.Join(keep, ",")
	}
	return s
}

func (e *Server) list(w http.ResponseWriter, r *http.Request) {
	var f map[string][]string
	json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []map[string]any{}
	for _, c := range e.Containers {
		if !matchLabels(c.Labels, f["label"]) {
			continue
		}
		out = append(out, map[string]any{"Id": c.ID, "Names": []string{c.Name}, "Image": c.Image, "State": c.Status, "Labels": c.Labels, "Pid": c.Pid})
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

func (e *Server) events(w http.ResponseWriter, r *http.Request) {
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

func (e *Server) container(w http.ResponseWriter, r *http.Request, rest string) {
	id, action, _ := strings.Cut(rest, "/")
	e.mu.Lock()
	c := e.find(id)
	if c == nil {
		e.mu.Unlock()
		msg(w, 404, "no container with name or ID %q found: no such container", id)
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
		e.event("remove", c)
		cid := c.ID
		e.mu.Unlock()
		reply(w, 200, []map[string]any{{"Id": cid, "Err": nil}})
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
		sandbox := ""
		if cp.NetworkMode == "none" && cp.Pid > 0 { // as Podman does for a container with no network of its own
			sandbox = fmt.Sprintf("/proc/%d/ns/net", cp.Pid)
		}
		reply(w, 200, map[string]any{
			"Id": cp.ID, "Name": cp.Name,
			"State":           map[string]any{"Status": cp.Status, "Running": cp.Status == "running", "Pid": cp.Pid, "ExitCode": cp.ExitCode},
			"Config":          map[string]any{"Image": cp.Image, "Labels": cp.Labels, "Env": cp.Env},
			"HostConfig":      map[string]any{"Memory": cp.MemoryBytes, "NanoCpus": cp.NanoCPUs, "NetworkMode": cp.NetworkMode},
			"Mounts":          mounts,
			"NetworkSettings": map[string]any{"SandboxKey": sandbox},
		})
	case action == "update":
		// the body is an OCI LinuxResources at the top level
		var b struct {
			Memory struct {
				Limit *int64 `json:"limit"`
			} `json:"memory"`
			CPU struct {
				Quota  *int64  `json:"quota"`
				Period *uint64 `json:"period"`
			} `json:"cpu"`
		}
		json.NewDecoder(r.Body).Decode(&b)
		if b.Memory.Limit != nil {
			c.MemoryBytes = *b.Memory.Limit
		}
		if b.CPU.Quota != nil && b.CPU.Period != nil && *b.CPU.Period > 0 {
			c.NanoCPUs = *b.CPU.Quota * 1_000_000_000 / int64(*b.CPU.Period)
		}
		e.mu.Unlock()
		reply(w, 201, map[string]any{"Warnings": []string{}})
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
		if r.URL.Query().Get("stdout") != "true" && r.URL.Query().Get("stderr") != "true" {
			e.mu.Unlock()
			msg(w, 400, "you must choose at least one stream")
			return
		}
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

func (e *Server) execAPI(w http.ResponseWriter, r *http.Request, rest string) {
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
		reply(w, 200, map[string]any{"ID": x.id, "ContainerID": x.container, "Running": running, "ExitCode": code, "Pid": pid})
	case "resize":
		rows, _ := strconv.Atoi(r.URL.Query().Get("h"))
		cols, _ := strconv.Atoi(r.URL.Query().Get("w"))
		e.mu.Lock()
		x.resized = [2]int{rows, cols}
		e.mu.Unlock()
		w.WriteHeader(200)
	case "kill":
		// Podman signals the exec session's own process, not what it started
		sig, err := strconv.Atoi(r.URL.Query().Get("signal"))
		e.mu.Lock()
		pid, running := x.pid, x.running
		e.mu.Unlock()
		switch {
		case err != nil:
			msg(w, 400, "bad signal %q", r.URL.Query().Get("signal"))
		case !running:
			msg(w, 409, "exec session %s is not running", x.id)
		default:
			syscall.Kill(pid, syscall.Signal(sig))
			reply(w, 200, "OK")
		}
	case "start":
		io.Copy(io.Discard, r.Body) // a real Podman reads the request before it takes over the connection
		e.runExec(w, x)
	default:
		msg(w, 404, "unknown exec endpoint %s", action)
	}
}

// runExec hijacks the connection and runs the command locally, relaying its streams.
func (e *Server) runExec(w http.ResponseWriter, x *execState) {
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

// SetAnonymousVolume gives a container a volume Podman made for the image, as `docker run` does for a VOLUME line.
func (e *Server) SetAnonymousVolume(nameOrID, volume, target string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.find(nameOrID); c != nil {
		if c.Anonymous == nil {
			c.Anonymous = map[string]string{}
		}
		c.Anonymous[volume] = target
	}
}
