package agent

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func init() {
	// Shorter than production so the tests that wait for a grace period stay quick.
	requestTimeout = 500 * time.Millisecond
	drainGrace = 300 * time.Millisecond
	killGrace = 300 * time.Millisecond
	closeGrace = 300 * time.Millisecond
}

// lockedBuffer is a Writer safe for the goroutine Run writes from and the test reading it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *lockedBuffer) Len() int       { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Len() }

// testServer serves on a unix socket and returns a function that connects to it.
func testServer(t *testing.T, s *Server) func() FrameConn {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { s.Serve(l); close(done) }()
	t.Cleanup(func() { l.Close(); <-done })
	return func() FrameConn {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		return NewStreamConn(c)
	}
}

type result struct {
	out, err string
	exit     Exit
	runErr   error
}

func run(t *testing.T, dial func() FrameConn, req Request, in IO) result {
	t.Helper()
	var out, errb lockedBuffer
	if in.Stdout == nil {
		in.Stdout = &out
	}
	in.Stderr = &errb
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	e, err := Run(ctx, dial(), req, in)
	return result{out.String(), errb.String(), e, err}
}

func TestExitStatusAndStreams(t *testing.T) {
	dial := testServer(t, &Server{})
	r := run(t, dial, Request{Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 7"}}, IO{})
	if r.runErr != nil {
		t.Fatal(r.runErr)
	}
	if r.out != "out\n" || r.err != "err\n" || r.exit.Code != 7 {
		t.Fatalf("got out=%q err=%q exit=%+v", r.out, r.err, r.exit)
	}
}

func TestStdinReachesTheCommandAndEndsWithEOF(t *testing.T) {
	dial := testServer(t, &Server{})
	r := run(t, dial, Request{Argv: []string{"cat"}}, IO{Stdin: strings.NewReader("hello\nworld\n")})
	if r.runErr != nil || r.out != "hello\nworld\n" || r.exit.Code != 0 {
		t.Fatalf("got %+v", r)
	}
}

func TestLargeOutputArrivesCompleteBeforeTheExit(t *testing.T) {
	dial := testServer(t, &Server{})
	const n = 3 << 20
	r := run(t, dial, Request{Argv: []string{"head", "-c", strconv.Itoa(n), "/dev/zero"}}, IO{})
	if r.runErr != nil || len(r.out) != n {
		t.Fatalf("got %d bytes, want %d (err %v)", len(r.out), n, r.runErr)
	}
}

func TestEnvironmentAndWorkingDirectory(t *testing.T) {
	dial := testServer(t, &Server{})
	dir := t.TempDir()
	r := run(t, dial, Request{
		Argv: []string{"sh", "-c", `echo "$FOO|$PATH|$(pwd)"`},
		Env:  []string{"FOO=a=b", "PATH=/bin:/usr/bin"},
		Cwd:  dir,
	}, IO{})
	if r.runErr != nil {
		t.Fatal(r.runErr)
	}
	// pwd may resolve symlinks of the temp dir, so compare the base name.
	got := strings.TrimSpace(r.out)
	if !strings.HasPrefix(got, "a=b|/bin:/usr/bin|") || filepath.Base(got) != filepath.Base(dir) {
		t.Fatalf("got %q", got)
	}
}

func TestCommandResolvedOnTheRequestsPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mytool"), []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dial := testServer(t, &Server{})
	r := run(t, dial, Request{Argv: []string{"mytool"}, Env: []string{"PATH=" + dir + ":/bin:/usr/bin"}}, IO{})
	if r.runErr != nil || r.out != "mine\n" {
		t.Fatalf("got %+v", r)
	}
}

func TestCommandNotFoundIsReportedLikeAShell(t *testing.T) {
	dial := testServer(t, &Server{})
	r := run(t, dial, Request{Argv: []string{"definitely-not-a-command"}}, IO{})
	if r.runErr != nil || r.exit.Code != 127 || !strings.Contains(r.err, "command not found") {
		t.Fatalf("got %+v", r)
	}
	dir := t.TempDir()
	noexec := filepath.Join(dir, "f")
	os.WriteFile(noexec, []byte("x"), 0o644)
	r = run(t, dial, Request{Argv: []string{noexec}}, IO{})
	if r.runErr != nil || r.exit.Code != 126 || !strings.Contains(r.err, "permission denied") {
		t.Fatalf("not executable: got %+v", r)
	}
}

func TestMissingWorkingDirectoryIsAnError(t *testing.T) {
	dial := testServer(t, &Server{})
	r := run(t, dial, Request{Argv: []string{"true"}, Cwd: "/no/such/dir"}, IO{})
	var re *RemoteError
	if !asRemote(r.runErr, &re) || !strings.Contains(re.Msg, "working directory") {
		t.Fatalf("got %+v", r)
	}
}

func asRemote(err error, target **RemoteError) bool {
	re, ok := err.(*RemoteError)
	if ok {
		*target = re
	}
	return ok
}

func TestSignalIsDeliveredAndReportedInTheExit(t *testing.T) {
	dial := testServer(t, &Server{})
	sig := make(chan string, 1)
	go func() { time.Sleep(300 * time.Millisecond); sig <- "TERM" }()
	start := time.Now()
	r := run(t, dial, Request{Argv: []string{"sleep", "60"}}, IO{Signals: sig})
	if r.runErr != nil || r.exit.Signal != "TERM" || r.exit.Code != 143 {
		t.Fatalf("got %+v", r)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("took too long")
	}
}

func TestSignalReachesTheWholeProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "child.pid")
	dial := testServer(t, &Server{})
	sig := make(chan string, 1)
	go func() {
		waitFor(t, func() bool { _, err := os.Stat(pidfile); return err == nil }, "child pid file")
		sig <- "KILL"
	}()
	// The shell starts a child and waits for it, so only a group-wide signal stops the child.
	r := run(t, dial, Request{Argv: []string{"sh", "-c", "sleep 60 & echo $! > " + pidfile + "; wait"}}, IO{Signals: sig})
	if r.exit.Signal != "KILL" {
		t.Fatalf("got %+v", r)
	}
	pid := readPID(t, pidfile)
	waitFor(t, func() bool { return !alive(pid) }, "the child to be killed with its group")
}

func TestHangUpKillsTheCommand(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	dial := testServer(t, &Server{})
	fc := dial()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sh", "-c", "echo $$ > " + pidfile + "; exec sleep 60"}})
	fc.WriteFrame(f)
	waitFor(t, func() bool { b, _ := os.ReadFile(pidfile); return strings.HasSuffix(string(b), "\n") }, "the command to start")
	pid := readPID(t, pidfile)
	fc.Close() // the host goes away
	waitFor(t, func() bool { return !alive(pid) }, "the command to be killed after the hang-up")
}

func TestHangUpKillsACommandThatIgnoresSIGHUP(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	dial := testServer(t, &Server{})
	fc := dial()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sh", "-c", "trap '' HUP; echo $$ > " + pidfile + "; while :; do sleep 1; done"}})
	fc.WriteFrame(f)
	waitFor(t, func() bool { b, _ := os.ReadFile(pidfile); return strings.HasSuffix(string(b), "\n") }, "the command to start")
	pid := readPID(t, pidfile)
	fc.Close()
	waitFor(t, func() bool { return !alive(pid) }, "the stubborn command to be killed")
}

func TestACommandThatDoesNotReadStdinStillTakesSignals(t *testing.T) {
	dial := testServer(t, &Server{})
	sig := make(chan string, 1)
	// Far more input than the pipe and the queue can hold, to a command that never reads it.
	in := &repeatReader{chunk: bytes.Repeat([]byte("x"), 32<<10), n: 400}
	go func() { time.Sleep(700 * time.Millisecond); sig <- "TERM" }()
	r := run(t, dial, Request{Argv: []string{"sleep", "60"}}, IO{Stdin: in, Signals: sig})
	if r.runErr != nil || r.exit.Signal != "TERM" {
		t.Fatalf("got %+v", r)
	}
}

type repeatReader struct {
	chunk []byte
	n     int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, os.ErrClosed
	}
	r.n--
	return copy(p, r.chunk), nil
}

func TestExitArrivesEvenIfADescendantKeepsTheOutputOpen(t *testing.T) {
	dial := testServer(t, &Server{})
	start := time.Now()
	// The background sleep inherits stdout, so the stream stays open after the shell is gone.
	r := run(t, dial, Request{Argv: []string{"sh", "-c", "sleep 30 & echo done"}}, IO{})
	if r.runErr != nil || r.out != "done\n" || r.exit.Code != 0 {
		t.Fatalf("got %+v", r)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("waited for the background process")
	}
}

func TestSessionLimit(t *testing.T) {
	dial := testServer(t, &Server{MaxSessions: 1})
	first := dial()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sleep", "60"}})
	first.WriteFrame(f)
	time.Sleep(200 * time.Millisecond)
	r := run(t, dial, Request{Argv: []string{"true"}}, IO{})
	var re *RemoteError
	if !asRemote(r.runErr, &re) || !strings.Contains(re.Msg, "too many") {
		t.Fatalf("got %+v", r)
	}
	first.Close()
	// The slot comes back once the first command has been killed.
	waitFor(t, func() bool {
		return run(t, dial, Request{Argv: []string{"true"}}, IO{}).runErr == nil
	}, "the session slot to be released")
}

func TestBadRequestsAreRefused(t *testing.T) {
	dial := testServer(t, &Server{})
	for name, req := range map[string]Request{
		"newer protocol": {Version: Version + 1},
		"relative cwd":   {Version: Version, Cwd: "tmp"},
		"nul in arg":     {Version: Version, Argv: []string{"a\x00b"}},
		"bad env":        {Version: Version, Env: []string{"NOEQUALS"}},
	} {
		fc := dial()
		f, _ := NewFrame(TypeRequest, req)
		fc.WriteFrame(f)
		got, err := fc.ReadFrame()
		if err != nil || got.Type != TypeError {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
		fc.Close()
	}
	// Not a request first.
	fc := dial()
	fc.WriteFrame(Frame{Type: TypeStdin, Data: []byte("x")})
	if got, err := fc.ReadFrame(); err != nil || got.Type != TypeError {
		t.Errorf("stdin first: got %+v, %v", got, err)
	}
	fc.Close()
	// Unknown field in the request payload.
	fc = dial()
	fc.WriteFrame(Frame{Type: TypeRequest, Data: []byte(`{"version":1,"sudo":true}`)})
	if got, err := fc.ReadFrame(); err != nil || got.Type != TypeError {
		t.Errorf("unknown field: got %+v, %v", got, err)
	}
	fc.Close()
}

func TestASilentPeerIsDropped(t *testing.T) {
	dial := testServer(t, &Server{})
	fc := dial()
	defer fc.Close()
	done := make(chan error, 1)
	go func() { _, err := fc.ReadFrame(); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected the connection to be closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a peer that never sent a request was not dropped")
	}
}

func TestAllowRejectsPeers(t *testing.T) {
	dial := testServer(t, &Server{Allow: func(net.Addr) bool { return false }})
	fc := dial()
	defer fc.Close()
	fc.WriteFrame(Frame{Type: TypeRequest, Data: []byte("{}")})
	if _, err := fc.ReadFrame(); err == nil {
		t.Fatal("a rejected peer got an answer")
	}
}

func TestSecondHostFrameTypesAfterStartAreNotAccepted(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	dial := testServer(t, &Server{})
	fc := dial()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sh", "-c", "echo $$ > " + pidfile + "; exec sleep 60"}})
	fc.WriteFrame(f)
	waitFor(t, func() bool { b, _ := os.ReadFile(pidfile); return strings.HasSuffix(string(b), "\n") }, "the command to start")
	pid := readPID(t, pidfile)
	fc.WriteFrame(Frame{Type: TypeStdout, Data: []byte("spoof")}) // an agent-side type from the host
	waitFor(t, func() bool { return !alive(pid) }, "the command to be stopped")
	fc.Close()
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("pid file %q: %v", b, err)
	}
	return pid
}

// alive reports whether a process exists and is not a zombie waiting to be reaped.
func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i >= 0 && i+2 < len(s) && s[i+2] != 'Z'
}

func TestStdinLargerThanTheWindowFlowsThroughACommandThatReadsIt(t *testing.T) {
	dial := testServer(t, &Server{})
	const n = 3 << 20 // many windows' worth: only works if the agent returns credit as cat consumes
	in := &repeatReader{chunk: bytes.Repeat([]byte("y"), 32<<10), n: n / (32 << 10)}
	var out lockedBuffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	in2 := &eofAfter{r: in}
	exit, err := Run(ctx, dial(), Request{Argv: []string{"cat"}}, IO{Stdin: in2, Stdout: &out})
	if err != nil || exit.Code != 0 || out.Len() != n {
		t.Fatalf("got %d bytes, want %d (exit %+v, err %v)", out.Len(), n, exit, err)
	}
}

// eofAfter turns repeatReader's end into io.EOF.
type eofAfter struct{ r *repeatReader }

func (e *eofAfter) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil {
		return 0, io.EOF
	}
	return n, nil
}

// An empty frame takes nothing from the window, so a host could send millions of them and the guest would queue every one.
func TestEmptyStdinFramesAreNotQueued(t *testing.T) {
	q := NewStdinQueue()
	for i := 0; i < 1_000_000; i++ {
		if !q.Push(nil, true) || !q.Push([]byte{}, true) {
			t.Fatal("an empty frame is not an error, it is nothing")
		}
	}
	q.mu.Lock()
	n, held := len(q.items), q.bytes
	q.mu.Unlock()
	if n != 0 || held != 0 {
		t.Errorf("%d items and %d bytes queued for empty frames", n, held)
	}
	if !q.Push([]byte("x"), true) {
		t.Error("a real byte is refused after the empty frames")
	}
	if it, ok := q.Pop(); !ok || string(it.Data) != "x" {
		t.Errorf("Pop = %q, %v", it.Data, ok)
	}
	// an uncounted item (the end of file typed at a terminal) is still queued as before
	q.Push([]byte{0x04}, false)
	if it, ok := q.Pop(); !ok || it.Counted || len(it.Data) != 1 {
		t.Errorf("uncounted item: %+v %v", it, ok)
	}
}
