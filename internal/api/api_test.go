package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/api/apitest"
	"github.com/htcosta/baryon/internal/caller"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/vm"
)

func shortSocket(t *testing.T) string { return filepath.Join(shortDir(t), "baryon.sock") }

// shortDir is a directory whose path is short enough for a unix socket in it.
func shortDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if len(d) > 60 {
		var err error
		if d, err = os.MkdirTemp("/dev/shm", "bnapi"); err != nil {
			t.Skip("no short dir for a unix socket")
		}
		t.Cleanup(func() { os.RemoveAll(d) })
	}
	return d
}

// serve starts the server on a unix socket and returns an HTTP client for it.
func serve(t *testing.T, s *Server) (*http.Client, string) {
	t.Helper()
	sock := shortSocket(t)
	l, err := Listen(sock, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Serve(ctx, l); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return after its context was canceled")
		}
	})
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}, sock
}

func do(t *testing.T, c *http.Client, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://baryon"+path, strings.NewReader(body))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPeerCredentialsAreTheCallers(t *testing.T) {
	var got Cred
	var known bool
	s := &Server{Backend: apitest.New(), Authorize: func(c Cred) error { got, known = c, true; return nil }}
	c, _ := serve(t, s)
	if code, _ := do(t, c, "GET", "/v1/instances", ""); code != 200 {
		t.Fatalf("status %d", code)
	}
	if !known || got.UID != uint32(os.Getuid()) || got.PID != int32(os.Getpid()) {
		t.Errorf("cred = %+v (known %v), want this process (uid %d pid %d)", got, known, os.Getuid(), os.Getpid())
	}
}

func TestDeniedCallersNeverReachTheBackend(t *testing.T) {
	b := apitest.New()
	s := &Server{Backend: b, Authorize: func(Cred) error { return errors.New("no way") }}
	c, _ := serve(t, s)
	for _, req := range [][2]string{{"GET", "/v1/instances"}, {"POST", "/v1/instances"}, {"POST", "/v1/instances/a/start"}, {"DELETE", "/v1/instances/a"}, {"GET", "/v1/events"}} {
		code, body := do(t, c, req[0], req[1], `{"name":"a","image":"x"}`)
		if code != http.StatusForbidden || !strings.Contains(body, "no way") {
			t.Errorf("%s %s = %d %s", req[0], req[1], code, body)
		}
	}
	if calls := b.CallsSnapshot(); len(calls) != 0 {
		t.Errorf("the backend was called: %v", calls)
	}
}

func TestCallerWithoutCredentialsIsDenied(t *testing.T) {
	// A connection whose identity cannot be read (not a unix socket) must not pass when
	// authorization is on.
	s := &Server{Backend: apitest.New(), Authorize: func(Cred) error { return nil }}
	req, _ := http.NewRequest("GET", "/v1/instances", nil)
	rec := newRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.code)
	}
}

type recorder struct {
	code int
	hdr  http.Header
	body strings.Builder
}

func newRecorder() *recorder                    { return &recorder{code: 200, hdr: http.Header{}} }
func (r *recorder) Header() http.Header         { return r.hdr }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recorder) WriteHeader(code int)        { r.code = code }

func TestGroupAuthorizer(t *testing.T) {
	a := GroupAuthorizer("baryon-group-that-does-not-exist")
	self := uint32(os.Getuid())
	if err := a(Cred{UID: 0}); err != nil {
		t.Errorf("root: %v", err)
	}
	if err := a(Cred{UID: self}); err != nil {
		t.Errorf("the daemon's own user: %v", err)
	}
	err := a(Cred{UID: self + 12345, GID: 4242})
	if err == nil || !strings.Contains(err.Error(), "not a member") {
		t.Errorf("stranger: %v", err)
	}
}

func TestStrictRequestBodies(t *testing.T) {
	b := apitest.New()
	c, _ := serve(t, &Server{Backend: b})
	for name, body := range map[string]string{
		"unknown field": `{"name":"a","image":"x","cpu":2}`,
		"trailing data": `{"name":"a","image":"x"} {"name":"b"}`,
		"not json":      `name: a`,
		"wrong type":    `{"name":"a","image":"x","cpus":"two"}`,
		"empty":         ``,
		"oversize":      `{"name":"a","image":"` + strings.Repeat("x", 2<<20) + `"}`,
	} {
		code, resp := do(t, c, "POST", "/v1/instances", body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d (%s)", name, code, resp[:min(len(resp), 100)])
		}
	}
	if calls := b.CallsSnapshot(); len(calls) != 0 {
		t.Errorf("a rejected body reached the backend: %v", calls)
	}
}

func TestErrorStatusMapping(t *testing.T) {
	c, _ := serve(t, &Server{Backend: apitest.New()})
	do(t, c, "POST", "/v1/instances", `{"name":"a","image":"x"}`)
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/v1/instances/nope", "", 404},
		{"DELETE", "/v1/instances/nope", "", 404},
		{"POST", "/v1/instances/nope/start", "", 404},
		{"POST", "/v1/instances", `{"name":"a","image":"x"}`, 409},        // exists
		{"POST", "/v1/instances/a/stop", "", 409},                         // not running
		{"POST", "/v1/instances", `{"name":"Bad Name","image":"x"}`, 400}, // invalid
		{"POST", "/v1/instances/a/stop?force=maybe", "", 400},
		{"GET", "/v1/nothing", "", 404},
		{"PUT", "/v1/instances", "", 405},
	} {
		if code, body := do(t, c, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("%s %s = %d (%s), want %d", tc.method, tc.path, code, strings.TrimSpace(body), tc.want)
		}
	}
	do(t, c, "POST", "/v1/instances/a/start", "")
	if code, _ := do(t, c, "POST", "/v1/instances/a/start", ""); code != 409 {
		t.Errorf("second start = %d, want 409", code)
	}
	if code, _ := do(t, c, "DELETE", "/v1/instances/a", ""); code != 409 {
		t.Errorf("delete of a running instance = %d, want 409", code)
	}
}

func TestErrorBodiesAreJSON(t *testing.T) {
	c, _ := serve(t, &Server{Backend: apitest.New()})
	code, body := do(t, c, "GET", "/v1/instances/nope", "")
	var eb ErrorBody
	if code != 404 || json.Unmarshal([]byte(body), &eb) != nil || !strings.Contains(eb.Error, "nope") {
		t.Errorf("%d %q", code, body)
	}
}

func TestJSONShapeOfAnInstance(t *testing.T) {
	c, _ := serve(t, &Server{Backend: apitest.New()})
	code, body := do(t, c, "POST", "/v1/instances", `{"name":"web1","image":"debian-13","cpus":2,"memory":"2GiB"}`)
	if code != 201 {
		t.Fatalf("%d %s", code, body)
	}
	var m map[string]any
	json.Unmarshal([]byte(body), &m)
	for k, want := range map[string]any{"name": "web1", "kind": "vm", "image": "debian-13", "cpus": float64(2), "state": "stopped", "mac": "52:54:00:00:00:01"} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v (body %s)", k, m[k], want, body)
		}
	}
}

func TestEventsStreamAndHeartbeat(t *testing.T) {
	b := apitest.New()
	s := &Server{Backend: b, heartbeat: 30 * time.Millisecond}
	c, _ := serve(t, s)
	resp, err := c.Get("http://baryon/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content type %q", ct)
	}
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	var sawKeepalive, sawEvent bool
	b.Publish(vm.Event{Instance: "a", Type: "started", Detail: "pid 1"})
	timeout := time.After(5 * time.Second)
	for !(sawKeepalive && sawEvent) {
		select {
		case l := <-lines:
			if l == ": keepalive" {
				sawKeepalive = true
			}
			if strings.HasPrefix(l, "data: ") && strings.Contains(l, `"type":"started"`) && strings.Contains(l, `"instance":"a"`) {
				sawEvent = true
			}
		case <-timeout:
			t.Fatalf("keepalive=%v event=%v", sawKeepalive, sawEvent)
		}
	}
}

func TestServeShutsDownWithAnOpenEventStream(t *testing.T) {
	b := apitest.New()
	sock := shortSocket(t)
	l, _ := Listen(sock, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { (&Server{Backend: b}).Serve(ctx, l); close(done) }()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	resp, err := c.Get("http://baryon/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for b.Subscribers() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve hung on an open event stream")
	}
	if n := b.Subscribers(); n != 0 {
		t.Errorf("%d subscriptions leaked", n)
	}
}

func TestListen(t *testing.T) {
	sock := shortSocket(t)
	l, err := Listen(sock, "baryon")
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(sock)
	if fi.Mode().Perm() != 0o660 || fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("socket mode = %v", fi.Mode())
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	if _, err := Listen(sock, "baryon"); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Errorf("a live socket must not be taken over: %v", err)
	}
	l.Close()
	wg.Wait()

	// The closed listener left its socket file behind (a crashed daemon does the same).
	os.WriteFile(sock, nil, 0o600) // ensure something stale is there
	l2, err := Listen(sock, "baryon")
	if err != nil {
		t.Fatalf("a stale socket file must be replaced: %v", err)
	}
	l2.Close()
}

// The socket must never exist with a wider mode than 0660, whatever the umask of the daemon's process, and the umask
// (which belongs to the whole process) must come back as it was.
func TestListenMakesTheSocketPrivateWhateverTheUmask(t *testing.T) {
	for _, umask := range []int{0o000, 0o022, 0o077} {
		old := syscall.Umask(umask)
		sock := shortSocket(t)
		l, err := Listen(sock, "baryon")
		got := syscall.Umask(old) // reads the umask Listen left, and puts the original back
		if err != nil {
			t.Fatal(err)
		}
		if got != umask {
			t.Errorf("umask %#o: Listen left the process umask at %#o", umask, got)
		}
		fi, err := os.Stat(sock)
		if err != nil || fi.Mode().Perm() != 0o660 {
			t.Errorf("umask %#o: socket mode %v, want 0660 (%v)", umask, fi.Mode().Perm(), err)
		}
		l.Close()
	}
}

// With no group the daemon is a user's own: its socket is for that user alone, and the directory it makes for it too.
func TestListenWithoutAGroupIsForItsOwnerAlone(t *testing.T) {
	for _, umask := range []int{0o000, 0o022} {
		old := syscall.Umask(umask)
		dir := filepath.Join(shortDir(t), "baryon")
		sock := filepath.Join(dir, "baryon.sock")
		l, err := Listen(sock, "")
		syscall.Umask(old)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(sock)
		if err != nil || fi.Mode().Perm() != 0o600 || fi.Mode()&os.ModeSocket == 0 {
			t.Errorf("umask %#o: socket %v, want 0600 (%v)", umask, fi.Mode(), err)
		}
		if di, err := os.Stat(dir); err != nil || di.Mode().Perm() != 0o700 {
			t.Errorf("umask %#o: directory %v, want 0700 (%v)", umask, di.Mode(), err)
		}
		l.Close()
	}
}

func TestUpdateRoute(t *testing.T) {
	b := apitest.New()
	c, _ := serve(t, &Server{Backend: b})
	do(t, c, "POST", "/v1/instances", `{"name":"web1","image":"debian-13"}`)

	code, body := do(t, c, "PUT", "/v1/instances/web1", `{"name":"web1","image":"debian-13","cpus":4}`)
	var res struct {
		Changed []string `json:"changed"`
		DryRun  bool     `json:"dry_run"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || len(res.Changed) != 1 || res.Changed[0] != "cpus" || res.DryRun {
		t.Fatalf("update: %d %s", code, body)
	}

	code, body = do(t, c, "PUT", "/v1/instances/web1?dry_run=true", `{"name":"web1","image":"debian-13","cpus":8}`)
	if code != 200 || !strings.Contains(body, `"dry_run":true`) {
		t.Errorf("dry run: %d %s", code, body)
	}
	if got := b.CallsSnapshot(); got[len(got)-1] != "Update web1 dry=true" {
		t.Errorf("calls = %v", got)
	}

	for name, tc := range map[string]struct {
		path, body string
		want       int
	}{
		"missing":         {"/v1/instances/nope", `{"name":"nope","image":"x"}`, 404},
		"immutable":       {"/v1/instances/web1", `{"name":"web1","image":"other"}`, 400},
		"unknown field":   {"/v1/instances/web1", `{"name":"web1","image":"debian-13","cpu":2}`, 400},
		"trailing data":   {"/v1/instances/web1", `{"name":"web1","image":"debian-13"} {}`, 400},
		"empty body":      {"/v1/instances/web1", ``, 400},
		"invalid dry_run": {"/v1/instances/web1?dry_run=maybe", `{"name":"web1","image":"debian-13","cpus":9}`, 400},
	} {
		if code, resp := do(t, c, "PUT", tc.path, tc.body); code != tc.want {
			t.Errorf("%s: %d (%s), want %d", name, code, strings.TrimSpace(resp), tc.want)
		}
	}
}

func TestABadDryRunValueChangesNothing(t *testing.T) {
	b := apitest.New()
	c, _ := serve(t, &Server{Backend: b})
	do(t, c, "POST", "/v1/instances", `{"name":"web1","image":"debian-13"}`)
	do(t, c, "PUT", "/v1/instances/web1?dry_run=maybe", `{"name":"web1","image":"debian-13","cpus":9}`)
	for _, call := range b.CallsSnapshot() {
		if strings.HasPrefix(call, "Update") {
			t.Errorf("the backend was called: %v", b.CallsSnapshot())
		}
	}
}

// whoSpy records who the daemon says is asking when an instance is created.
type whoSpy struct {
	*apitest.Backend
	id caller.Identity
	ok bool
}

func (s *whoSpy) Create(ctx context.Context, spec instance.Spec) (*instance.Instance, error) {
	s.id, s.ok = caller.From(ctx)
	return s.Backend.Create(ctx, spec)
}

// A VM with a window belongs to whoever created it, which the daemon learns from the kernel and not from the request.
func TestTheCallersIdentityFromTheSocketReachesTheBackend(t *testing.T) {
	spy := &whoSpy{Backend: apitest.New()}
	c, _ := serve(t, &Server{Backend: spy})
	// a request cannot name its owner: the field does not exist for it
	if status, out := do(t, c, "POST", "/v1/instances", `{"name":"web1","image":"debian-13","owner_uid":0}`); status != http.StatusBadRequest || !strings.Contains(out, "owner_uid") {
		t.Fatalf("a body with an owner: %d %s", status, out)
	}
	if status, out := do(t, c, "POST", "/v1/instances", `{"name":"web1","image":"debian-13"}`); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, out)
	}
	if !spy.ok || spy.id.UID != uint32(os.Getuid()) || spy.id.GID != uint32(os.Getgid()) {
		t.Errorf("the backend was told %+v (known %v), want this process's %d:%d", spy.id, spy.ok, os.Getuid(), os.Getgid())
	}
}
