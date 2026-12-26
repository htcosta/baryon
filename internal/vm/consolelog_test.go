package vm

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTheLogRotatesAndKeepsTwoFiles(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 10; i++ { // 10 x 30 bytes through a 100-byte limit
		l.Write([]byte(fmt.Sprintf("%029d\n", i)))
	}
	all, err := readLogs(filepath.Join(dir, consoleLogName))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) > 200 || !strings.HasSuffix(string(all), fmt.Sprintf("%029d\n", 9)) {
		t.Fatalf("%d bytes kept, tail %q: the newest output must survive and the total stay bounded", len(all), all[max(0, len(all)-35):])
	}
	if _, err := os.Stat(filepath.Join(dir, consoleLogName+".2")); err == nil {
		t.Error("more than two files were kept")
	}
	if st, _ := os.Stat(filepath.Join(dir, consoleLogName)); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v: a console may print secrets", st.Mode().Perm())
	}
}

func TestLastLines(t *testing.T) {
	data := []byte("a\nb\nc\nd\n")
	for n, want := range map[int]string{0: "", 1: "d\n", 2: "c\nd\n", 4: "a\nb\nc\nd\n", 9: "a\nb\nc\nd\n"} {
		if got := string(lastLines(data, n)); got != want {
			t.Errorf("last %d = %q, want %q", n, got, want)
		}
	}
	if got := string(lastLines([]byte("a\nb"), 1)); got != "b" {
		t.Errorf("an unterminated last line: %q", got)
	}
}

func TestANilLogIsHarmless(t *testing.T) {
	var l *logFile
	l.Write([]byte("x"))
	l.Mark("m")
	l.Close()
}

func logs(t *testing.T, m *Manager, name string, o LogsOptions) string {
	t.Helper()
	var b bytes.Buffer
	if err := m.Logs(context.Background(), name, o, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestWhatTheGuestPrintedIsKeptAndReadableAfterItStops(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	s, _ := e.m.Console("web1", true)
	read(t, s, "fake qemu console")
	s.Write([]byte("hello\n"))
	read(t, s, "echo: hello")
	s.Close()
	if _, err := e.m.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}

	got := logs(t, e.m, "web1", LogsOptions{Tail: -1})
	for _, want := range []string{"instance started]", "fake qemu console", "echo: hello"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
	if tail := logs(t, e.m, "web1", LogsOptions{Tail: 1}); strings.Count(tail, "\n") > 1 || !strings.Contains(tail, "echo: hello") {
		t.Errorf("tail 1 = %q", tail)
	}
	// A second boot adds to the same log, marked.
	e.m.Start(context.Background(), "web1")
	if got := logs(t, e.m, "web1", LogsOptions{Tail: -1}); strings.Count(got, "instance started]") != 2 {
		t.Errorf("the second session is not marked:\n%s", got)
	}
}

func TestFollowingTheLogEndsWhenTheInstanceStops(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	s, _ := e.m.Console("web1", true)
	read(t, s, "fake qemu console")

	var b lockedBuf
	done := make(chan error, 1)
	go func() { done <- e.m.Logs(context.Background(), "web1", LogsOptions{Follow: true, Tail: 0}, &b) }()
	time.Sleep(300 * time.Millisecond)
	s.Write([]byte("later\n"))
	read(t, s, "echo: later")
	s.Close()
	waitFor(t, "the followed log to show new output", func() bool { return strings.Contains(b.String(), "echo: later") })
	if strings.Contains(b.String(), "fake qemu console") {
		t.Errorf("--tail 0 --follow showed old output: %q", b.String())
	}
	e.m.Stop(context.Background(), "web1", false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("following did not end when the instance stopped")
	}
}

func TestFollowingEndsWhenTheClientLeaves(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.m.Logs(ctx, "web1", LogsOptions{Follow: true, Tail: -1}, &lockedBuf{}) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Logs ignored its context")
	}
}

func TestLogsOfAnUnknownInstanceAndOfOneThatNeverRan(t *testing.T) {
	e := newEnv(t, "")
	if err := e.m.Logs(context.Background(), "nope", LogsOptions{Tail: -1}, &bytes.Buffer{}); err == nil {
		t.Error("an unknown instance")
	}
	e.add(t, "idle", false, false)
	if got := logs(t, e.m, "idle", LogsOptions{Tail: -1}); got != "" {
		t.Errorf("an instance that never ran has log %q", got)
	}
}

func TestTheLogSurvivesATakeoverAndSaysSo(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	s, _ := e.m.Console("web1", true)
	read(t, s, "fake qemu console")
	s.Close()
	e.m.Release()
	next := e.successor(t)
	next.Adopt(context.Background())
	// The banner of the new connection arrives a moment after Adopt returns.
	waitFor(t, "the reattached console's banner in the log", func() bool {
		return strings.Count(logs(t, next, "web1", LogsOptions{Tail: -1}), "fake qemu console") == 2
	})
	if got := logs(t, next, "web1", LogsOptions{Tail: -1}); !strings.Contains(got, "console reattached") {
		t.Errorf("log:\n%s", got)
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
