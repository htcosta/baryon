package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// attach runs `bunk console` with a pipe for stdin and returns the pipe, the output so far, and the result.
func attach(t *testing.T, sock string, args ...string) (stdin *io.PipeWriter, out func() string, errOut func() string, done <-chan error) {
	t.Helper()
	pr, pw := io.Pipe()
	var mu sync.Mutex
	var o, e bytes.Buffer
	ch := make(chan error, 1)
	go func() {
		root := NewRoot(Options{Stdin: pr, Stdout: &lockedWriter{&mu, &o}, Stderr: &lockedWriter{&mu, &e}})
		root.SetArgs(append([]string{"--socket", sock, "console"}, args...))
		ch <- root.ExecuteContext(context.Background())
	}()
	get := func(b *bytes.Buffer) func() string {
		return func() string { mu.Lock(); defer mu.Unlock(); return b.String() }
	}
	t.Cleanup(func() { pw.Close() })
	return pw, get(&o), get(&e), ch
}

func TestConsoleCommandShowsHistoryTakesInputAndDetaches(t *testing.T) {
	sock, b := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13")
	stdin, out, errOut, done := attach(t, sock, "web1")

	waitFor(t, func() bool { return strings.Contains(out(), "fake console history") })
	stdin.Write([]byte("whoami\n"))
	waitFor(t, func() bool { return strings.Contains(out(), "echo: whoami") })
	stdin.Write([]byte("abc\x1ddef")) // text before the detach key is sent, what follows is not
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("detaching is a normal end, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl-] did not detach")
	}
	waitFor(t, func() bool { return strings.Contains(b.ConsoleInput(), "abc") })
	time.Sleep(50 * time.Millisecond)
	if got := b.ConsoleInput(); got != "whoami\nabc" {
		t.Errorf("the guest received %q: keys before Ctrl-] go through, the key and what follows do not", got)
	}
	if !strings.Contains(errOut(), "Ctrl-] to detach") || !strings.Contains(errOut(), "[detached]") {
		t.Errorf("stderr = %q", errOut())
	}
}

func TestConsoleCommandSaysWhenTheInstanceStops(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13")
	_, out, errOut, done := attach(t, sock, "web1", "--no-history")
	time.Sleep(100 * time.Millisecond)
	cmd(t, sock, "stop", "web1")
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the console did not end when the instance stopped")
	}
	if strings.Contains(out(), "history") || !strings.Contains(errOut(), "[console closed: the instance stopped]") {
		t.Errorf("out = %q, stderr = %q", out(), errOut())
	}
}

func TestConsoleCommandErrors(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--no-start")
	if r := cmd(t, sock, "console", "web1"); r.err == nil || !strings.Contains(r.err.Error(), "not running") {
		t.Errorf("stopped: %v", r.err)
	}
	if r := cmd(t, sock, "console", "ghost"); r.err == nil || !strings.Contains(r.err.Error(), "ghost") {
		t.Errorf("unknown: %v", r.err)
	}
	if r := cmd(t, sock, "console"); r.err == nil {
		t.Error("no name accepted")
	}
}
