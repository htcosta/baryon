package podman

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/agent"
	"github.com/htcosta/bunk/internal/podman/podmantest"
)

const managed = "bunk.managed=true"

func fixture(t *testing.T) (*Client, *podmantest.Server) {
	t.Helper()
	e := podmantest.Start(t)
	return New(e.Socket), e
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

// running creates and starts a labelled container from an image the fake already has.
func running(t *testing.T, c *Client, e *podmantest.Server, name string) string {
	t.Helper()
	e.Local["alpine:3"] = true
	id, err := c.Create(ctx(t), CreateOptions{Name: name, Image: "alpine:3", Labels: map[string]string{"bunk.managed": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx(t), id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestConnectUsesTheSocketAndSaysWhyNot(t *testing.T) {
	_, e := fixture(t)
	dir := t.TempDir()
	stale := filepath.Join(dir, "stale.sock")
	os.WriteFile(stale, nil, 0o600) // a leftover file where a socket used to be
	dead, _ := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "dead.sock"), Net: "unix"})
	dead.SetUnlinkOnClose(false)
	dead.Close() // the socket file stays behind, nothing listens

	c, err := Connect(ctx(t), "unix://"+e.Socket)
	if err != nil || c.Socket() != e.Socket {
		t.Fatalf("got %v, %v", c, err)
	}
	for name, tc := range map[string]struct{ socket, want string }{
		"missing":  {"unix://" + filepath.Join(dir, "missing.sock"), "is not there"},
		"stale":    {"unix://" + stale, "does not answer"},
		"dead":     {"unix://" + filepath.Join(dir, "dead.sock"), "does not answer"},
		"not unix": {"tcp://127.0.0.1:2375", "must be unix:///absolute/path"},
		"relative": {"unix://relative.sock", "must be unix:///absolute/path"},
	} {
		if _, err := Connect(ctx(t), tc.socket); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// Docker answers the same API; it is not what bunk is built on, and says so.
func TestAnotherEngineBehindTheSocketIsRefused(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/version") {
			io.WriteString(w, `{"Version":"27.0","ApiVersion":"1.46","Platform":{"Name":"Docker Engine - Community"}}`)
			return
		}
		io.WriteString(w, "OK")
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	if _, err := Connect(ctx(t), "unix://"+sock); err == nil || !strings.Contains(err.Error(), "not Podman") || !strings.Contains(err.Error(), "Docker is not supported") {
		t.Errorf("got %v", err)
	}
}

func TestTheDefaultSocketIsTheUsersOwnUnlessRoot(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
	got := DefaultSocket()
	if os.Geteuid() == 0 {
		if got != "/run/podman/podman.sock" {
			t.Errorf("root: %s", got)
		}
		return
	}
	if got != "/run/user/4242/podman/podman.sock" {
		t.Errorf("user: %s", got)
	}
}

func TestPingAndVersion(t *testing.T) {
	c, _ := fixture(t)
	if err := c.Ping(ctx(t)); err != nil {
		t.Fatal(err)
	}
	v, err := c.Version(ctx(t))
	if err != nil || v.APIVersion != "1.41" || v.Platform.Name != "Podman Engine (fake)" {
		t.Fatalf("got %+v, %v", v, err)
	}
	dead := New(filepath.Join(t.TempDir(), "none.sock"))
	if err := dead.Ping(ctx(t)); err == nil || !strings.Contains(err.Error(), "none.sock") {
		t.Fatalf("got %v", err)
	}
}

func TestPull(t *testing.T) {
	c, e := fixture(t)
	if has, err := c.HasImage(ctx(t), "alpine:3"); err != nil || has {
		t.Fatalf("before: %v %v", has, err)
	}
	var progress bytes.Buffer
	if err := c.Pull(ctx(t), "alpine:3", &progress); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress.String(), "Downloaded newer image") {
		t.Errorf("progress = %q", progress.String())
	}
	if has, _ := c.HasImage(ctx(t), "alpine:3"); !has {
		t.Error("the image is not there after pulling it")
	}
	// A failed pull is an error although Podman answered 200.
	err := c.Pull(ctx(t), "nope/none:1", nil)
	if err == nil || !strings.Contains(err.Error(), "pull access denied") {
		t.Fatalf("got %v", err)
	}
	var found bool
	for _, call := range e.CallsSnapshot() {
		found = found || call == "POST /images/create"
	}
	if !found {
		t.Error("no pull request was made")
	}
}

func TestSplitRef(t *testing.T) {
	for ref, want := range map[string][2]string{
		"alpine":                     {"alpine", ""},
		"alpine:3":                   {"alpine", "3"},
		"docker.io/library/nginx:1":  {"docker.io/library/nginx", "1"},
		"localhost:5000/app":         {"localhost:5000/app", ""},
		"localhost:5000/app:v2":      {"localhost:5000/app", "v2"},
		"nginx@sha256:abcdef":        {"nginx@sha256:abcdef", ""},
		"ghcr.io/x/y@sha256:abc:def": {"ghcr.io/x/y@sha256:abc:def", ""},
	} {
		if n, tag := splitRef(ref); n != want[0] || tag != want[1] {
			t.Errorf("%s: got %q %q, want %q %q", ref, n, tag, want[0], want[1])
		}
	}
}

func TestContainerLifecycle(t *testing.T) {
	c, e := fixture(t)
	e.Local["alpine:3"] = true
	id, err := c.Create(ctx(t), CreateOptions{
		Name: "web1", Image: "alpine:3", Cmd: []string{"sleep", "60"}, Env: []string{"A=b"}, NetworkMode: "none",
		MemoryBytes: 256 << 20, NanoCPUs: 2_000_000_000, Labels: map[string]string{"bunk.managed": "true", "bunk.instance": "web1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := e.Get(id)
	if got.Name != "web1" || got.NetworkMode != "none" || got.MemoryBytes != 256<<20 || got.NanoCPUs != 2e9 || strings.Join(got.Cmd, " ") != "sleep 60" || got.Labels["bunk.instance"] != "web1" {
		t.Fatalf("Podman got %+v", got)
	}
	ct, err := c.Inspect(ctx(t), "web1") // by name
	if err != nil || ct.State.Status != "created" || ct.State.Running || ct.Name != "web1" || ct.Config.Labels["bunk.managed"] != "true" {
		t.Fatalf("inspect: %+v, %v", ct, err)
	}
	if err := c.Start(ctx(t), id); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx(t), id); err != nil { // already running: 304, not an error
		t.Fatalf("second start: %v", err)
	}
	if ct, _ := c.Inspect(ctx(t), id); !ct.State.Running || ct.State.Pid == 0 {
		t.Fatalf("not running: %+v", ct.State)
	}
	if err := c.Stop(ctx(t), id, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(ctx(t), id, time.Second); err != nil { // already stopped
		t.Fatalf("second stop: %v", err)
	}
	if ct, _ := c.Inspect(ctx(t), id); ct.State.Running || ct.State.Status != "exited" {
		t.Fatalf("not stopped: %+v", ct.State)
	}
	if err := c.Remove(ctx(t), id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inspect(ctx(t), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after removal: %v", err)
	}
	if err := c.Remove(ctx(t), id, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
}

func TestCreateErrors(t *testing.T) {
	c, e := fixture(t)
	if _, err := c.Create(ctx(t), CreateOptions{Name: "x", Image: "missing:1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown image: %v", err)
	}
	e.Local["alpine:3"] = true
	if _, err := c.Create(ctx(t), CreateOptions{Name: "x", Image: "alpine:3"}); err != nil {
		t.Fatal(err)
	}
	_, err := c.Create(ctx(t), CreateOptions{Name: "x", Image: "alpine:3"})
	var ee *Error
	if !errors.Is(err, ErrConflict) || !errors.As(err, &ee) || !strings.Contains(ee.Message, "already in use") {
		t.Fatalf("duplicate name: %v", err)
	}
}

func TestKillAndList(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	e.Local["alpine:3"] = true
	c.Create(ctx(t), CreateOptions{Name: "foreign", Image: "alpine:3"}) // not ours
	l, err := c.List(ctx(t), managed)
	if err != nil || len(l) != 1 || l[0].Names[0] != "/a1" || l[0].State != "running" {
		t.Fatalf("got %+v, %v", l, err)
	}
	if err := c.Kill(ctx(t), id); err != nil {
		t.Fatal(err)
	}
	if ct, _ := c.Inspect(ctx(t), id); ct.State.Running || ct.State.ExitCode != 137 {
		t.Fatalf("after kill: %+v", ct.State)
	}
}

func TestLogsAreSeparatedByStream(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	var out, errb bytes.Buffer
	if err := c.Logs(ctx(t), id, LogsOptions{Tail: -1}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if out.String() != "hello from a1\n" || errb.String() != "warning from a1\n" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	if err := c.Logs(ctx(t), "nope", LogsOptions{}, &out, &errb); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown container: %v", err)
	}
}

func TestFollowedLogsEndWhenTheContainerStops(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	done := make(chan error, 1)
	var out bytes.Buffer
	go func() { done <- c.Logs(ctx(t), id, LogsOptions{Follow: true, Tail: -1}, &out, nil) }()
	select {
	case err := <-done:
		t.Fatalf("returned while the container runs: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	c.Stop(ctx(t), id, time.Second)
	select {
	case err := <-done:
		if err != nil || !strings.Contains(out.String(), "hello from a1") {
			t.Fatalf("got %v %q", err, out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("following did not end")
	}
}

func TestFollowedLogsEndWithTheContext(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	cx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Logs(cx, id, LogsOptions{Follow: true, Tail: -1}, nil, nil) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a cancelled follow is not an error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not end")
	}
}

func TestEventsOnlyForOurContainers(t *testing.T) {
	c, e := fixture(t)
	cx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Events(cx, managed)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	e.Local["alpine:3"] = true
	fid, _ := c.Create(ctx(t), CreateOptions{Name: "foreign", Image: "alpine:3"})
	c.Start(ctx(t), fid) // not ours: no events
	id := running(t, c, e, "a1")
	e.Crash("a1", 3)
	var seen []string
	timeout := time.After(5 * time.Second)
	for len(seen) < 4 {
		select {
		case ev := <-ch:
			if ev.ID == fid || ev.Attributes["name"] == "foreign" {
				t.Fatalf("event for a container that is not ours: %+v", ev)
			}
			seen = append(seen, ev.Action)
			if ev.ID != id || ev.Attributes["name"] != "a1" {
				t.Errorf("event %+v is not for a1", ev)
			}
		case <-timeout:
			t.Fatalf("saw only %v", seen)
		}
	}
	if strings.Join(seen, ",") != "create,start,die,stop" {
		t.Errorf("seen %v", seen)
	}
	cancel()
	for range ch { // the channel closes when the context ends
	}
}

func TestExecRunsAndReportsTheStatus(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	ex, err := c.StartExec(ctx(t), id, ExecOptions{Cmd: []string{"sh", "-c", "cat; echo \"$FOO in $(pwd)\" >&2; echo done; exit 6"}, Env: []string{"FOO=bar"}, WorkingDir: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	go func() { ex.Stdin().Write([]byte("typed\n")); ex.CloseStdin() }()
	var out, errb bytes.Buffer
	if err := ex.Copy(&out, &errb); err != nil {
		t.Fatal(err)
	}
	code, err := ex.ExitCode(ctx(t))
	if err != nil || code != 6 || out.String() != "typed\ndone\n" || errb.String() != "bar in /tmp\n" {
		t.Fatalf("code %d err %v stdout %q stderr %q", code, err, out.String(), errb.String())
	}
}

func TestExecErrors(t *testing.T) {
	c, e := fixture(t)
	if _, err := c.StartExec(ctx(t), "nope", ExecOptions{Cmd: []string{"true"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown container: %v", err)
	}
	e.Local["alpine:3"] = true
	id, _ := c.Create(ctx(t), CreateOptions{Name: "idle", Image: "alpine:3"})
	if _, err := c.StartExec(ctx(t), id, ExecOptions{Cmd: []string{"true"}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stopped container: %v", err)
	}
	rid := running(t, c, e, "a1")
	_, err := c.StartExec(ctx(t), rid, ExecOptions{Cmd: []string{"/no/such/binary"}})
	var ee *Error
	if !errors.As(err, &ee) || !strings.Contains(ee.Message, "exec failed") {
		t.Fatalf("missing binary: %v", err)
	}
}

// session runs one agent-protocol session through ServeExec, as the daemon does for a container.
func session(t *testing.T, c *Client, container string, req agent.Request, in agent.IO) (stdout, stderr string, exit agent.Exit, err error) {
	t.Helper()
	cl, srv := net.Pipe()
	go c.ServeExec(context.Background(), container, agent.NewStreamConn(srv))
	var o, e bytes.Buffer
	in.Stdout, in.Stderr = &o, &e
	cx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exit, err = agent.Run(cx, agent.NewStreamConn(cl), req, in)
	return o.String(), e.String(), exit, err
}

func TestServeExecSpeaksTheAgentProtocol(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	out, errOut, exit, err := session(t, c, id, agent.Request{Argv: []string{"sh", "-c", "cat; echo e >&2; exit 4"}, Env: []string{"X=1"}},
		agent.IO{Stdin: strings.NewReader("piped\n")})
	if err != nil || out != "piped\n" || errOut != "e\n" || exit.Code != 4 {
		t.Fatalf("got %q %q %+v %v", out, errOut, exit, err)
	}
}

func TestServeExecFlowControlsLargeInput(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	const n = 2 << 20 // many windows' worth
	in := strings.NewReader(strings.Repeat("z", n))
	out, _, exit, err := session(t, c, id, agent.Request{Argv: []string{"cat"}}, agent.IO{Stdin: in})
	if err != nil || exit.Code != 0 || len(out) != n {
		t.Fatalf("got %d bytes, exit %+v, err %v", len(out), exit, err)
	}
}

func TestServeExecOnATerminalFollowsResizes(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	resize := make(chan agent.Resize, 1)
	go func() { time.Sleep(300 * time.Millisecond); resize <- agent.Resize{Rows: 50, Cols: 132} }()
	// The fake has no real terminal; what is checked is that the size reaches Podman and that
	// terminal output is one stream.
	out, errOut, exit, err := session(t, c, id, agent.Request{Argv: []string{"sh", "-c", "echo out; echo err >&2; sleep 1"}, TTY: true, Rows: 24, Cols: 80},
		agent.IO{Resize: resize})
	if err != nil || exit.Code != 0 || errOut != "" || !strings.Contains(out, "out\n") || !strings.Contains(out, "err\n") {
		t.Fatalf("got %q %q %+v %v", out, errOut, exit, err)
	}
	if r, cl := e.LastResize(); r != 50 || cl != 132 {
		t.Errorf("Podman saw size %dx%d", r, cl)
	}
}

func TestServeExecDefaultsToAShellAndReportsFailures(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	out, _, exit, err := session(t, c, id, agent.Request{}, agent.IO{Stdin: strings.NewReader("echo from-the-shell\n")})
	if err != nil || !strings.Contains(out, "from-the-shell") || exit.Code != 0 {
		t.Fatalf("shell: %q %+v %v", out, exit, err)
	}
	_, _, _, err = session(t, c, id, agent.Request{Argv: []string{"/no/such"}}, agent.IO{})
	var re *agent.RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Msg, "exec failed") {
		t.Fatalf("missing binary: %v", err)
	}
	_, _, _, err = session(t, c, "nope", agent.Request{Argv: []string{"true"}}, agent.IO{})
	if !errors.As(err, &re) || !strings.Contains(re.Msg, "No such container") {
		t.Fatalf("unknown container: %v", err)
	}
}

func TestASignalReachesTheCommandAndWhatItStarted(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	sig := make(chan string, 1)
	done := make(chan struct{})
	var exit agent.Exit
	var err error
	go func() {
		defer close(done)
		// A shell whose child is the one that matters: a signal to the shell alone would leave `sleep` behind.
		_, _, exit, err = session(t, c, id, agent.Request{Argv: []string{"sh", "-c", "sleep 60 & wait"}}, agent.IO{Signals: sig})
	}()
	time.Sleep(500 * time.Millisecond) // let the command start
	sig <- "TERM"
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not end after SIGTERM")
	}
	if err != nil || exit.Code != 128+15 {
		t.Fatalf("exit %+v, err %v: a killed command is 128 plus the signal, as Podman report it", exit, err)
	}
}

func TestAClientThatGoesAwayTakesItsCommandWithIt(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	marker := filepath.Join(t.TempDir(), "pid")
	cl, srv := net.Pipe()
	served := make(chan struct{})
	go func() { c.ServeExec(context.Background(), id, agent.NewStreamConn(srv)); close(served) }()
	fc := agent.NewStreamConn(cl)
	req, _ := agent.NewFrame(agent.TypeRequest, agent.Request{Version: agent.Version, Argv: []string{"sh", "-c", "echo $$ > " + marker + "; exec sleep 60"}})
	fc.WriteFrame(req)
	var pid int
	deadline := time.Now().Add(10 * time.Second)
	for pid == 0 && time.Now().Before(deadline) {
		if b, err := os.ReadFile(marker); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("the command never started")
	}
	cl.Close() // the client is gone
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("the command outlived its client")
}

func TestDescendantsFindsTheWholeTree(t *testing.T) {
	proc := t.TempDir()
	stat := func(pid, ppid int, comm string) {
		os.MkdirAll(filepath.Join(proc, strconv.Itoa(pid)), 0o755)
		os.WriteFile(filepath.Join(proc, strconv.Itoa(pid), "stat"), []byte(fmt.Sprintf("%d (%s) S %d 1 1 0\n", pid, comm, ppid)), 0o644)
	}
	stat(10, 1, "init-ish")
	stat(20, 10, "sh")
	stat(21, 10, "a (weird) name") // a comm with spaces and parentheses must not confuse the parse
	stat(30, 20, "sleep")
	stat(99, 5, "unrelated")
	os.WriteFile(filepath.Join(proc, "self"), nil, 0o644) // not a pid
	got := descendants(proc, 10)
	sort.Ints(got)
	if want := []int{10, 20, 21, 30}; !slices.Equal(got, want) {
		t.Errorf("descendants = %v, want %v", got, want)
	}
}

func TestUsageOfARunningContainer(t *testing.T) {
	c, e := fixture(t)
	id := running(t, c, e, "a1")
	u, err := c.Usage(ctx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	// 50 MiB in use less 10 MiB of inactive page cache, as docker stats reports it.
	if u.MemBytes != 40<<20 || u.MemLimit != 256<<20 || u.CPUNanos < 1_000_000_000 || u.NetRx != 1000 || u.NetTx != 2000 || !u.HasNet || u.DiskRead != 4096 || u.DiskWrite != 8192 {
		t.Errorf("usage = %+v", u)
	}
}

// The reference is put into a request path, where a slash is allowed and "..", a query or an escape would reach another
// endpoint of Podman.
func TestAnImageReferenceThatChangesTheRequestIsRefusedBeforeAnythingIsSent(t *testing.T) {
	c, e := fixture(t)
	before := len(e.CallsSnapshot())
	for _, ref := range []string{"", "a/../../containers/x", "alpine:3?x=1", "alpine#3", "a b", "alpine%2f..", "a//b", "-alpine", "a\\b", "alpine\n3", strings.Repeat("a", 600)} {
		if _, err := c.HasImage(ctx(t), ref); err == nil || !strings.Contains(err.Error(), "not an image reference") {
			t.Errorf("HasImage(%q) = %v, want a refusal", ref, err)
		}
		if err := c.Pull(ctx(t), ref, nil); err == nil || !strings.Contains(err.Error(), "not an image reference") {
			t.Errorf("Pull(%q) = %v, want a refusal", ref, err)
		}
	}
	if after := len(e.CallsSnapshot()); after != before {
		t.Errorf("%d requests reached Podman for refused references", after-before)
	}
	for _, ref := range []string{"alpine:3", "docker.io/library/postgres:17", "ghcr.io/org/app@sha256:0123456789abcdef", "localhost:5000/team/app.v2_x-y:1.0"} {
		if err := checkImageRef(ref); err != nil {
			t.Errorf("%q is a fine reference: %v", ref, err)
		}
	}
}
