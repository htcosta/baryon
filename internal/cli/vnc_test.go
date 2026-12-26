package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/api/apitest"
)

var portRe = regexp.MustCompile(`127\.0\.0\.1:(\d+)`)

// consoleVNCRun runs `bunk console --vnc NAME` and returns what it prints to stderr (safe to read
// while it runs) and its result.
func consoleVNCRun(t *testing.T, sock, name string) (stderr func() string, done <-chan error, cancel context.CancelFunc) {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	root := NewRoot(Options{Stdout: &bytes.Buffer{}, Stderr: &lockedWriter{&mu, &buf}})
	root.SetArgs([]string{"--socket", sock, "console", "--vnc", name})
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { ch <- root.ExecuteContext(ctx) }()
	return func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }, ch, cancel
}

func TestConsoleVNCWithoutAViewerOpensOneLocalPort(t *testing.T) {
	old := vncViewers
	vncViewers = []string{"no-such-viewer-for-bunk-tests"}
	defer func() { vncViewers = old }()
	sock, _ := daemon(t)
	must(t, sock, "launch", "inst1", "--iso", writeISO(t), "--no-start")
	must(t, sock, "start", "inst1")

	stderr, done, cancel := consoleVNCRun(t, sock, "inst1")
	defer cancel()
	waitFor(t, func() bool { return portRe.MatchString(stderr()) })
	if !strings.Contains(stderr(), "no VNC viewer found") {
		t.Errorf("stderr = %q", stderr())
	}
	addr := "127.0.0.1:" + portRe.FindStringSubmatch(stderr())[1]
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	banner := make([]byte, len(apitest.FakeRFB))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, banner); err != nil || string(banner) != apitest.FakeRFB {
		t.Fatalf("banner %q, %v", banner, err)
	}
	c.Write([]byte("hello"))
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "hello" {
		t.Fatalf("echo %q, %v", got, err)
	}
	// The port took one connection; nobody else gets in.
	if c2, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c2.SetReadDeadline(time.Now().Add(time.Second))
		if n, _ := c2.Read(make([]byte, 1)); n != 0 {
			t.Error("a second connection was served")
		}
		c2.Close()
	}
	c.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a viewer leaving is a normal end: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not end after the viewer left")
	}
}

func TestConsoleVNCStartsAViewerWithTheRightArguments(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "args")
	script := "#!/bin/sh\necho \"$@\" > " + out + "\n"
	tiger := filepath.Join(dir, "vncviewer")
	virt := filepath.Join(dir, "remote-viewer")
	for _, p := range []string{tiger, virt} {
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := vncViewers
	defer func() { vncViewers = old }()
	sock, _ := daemon(t)
	must(t, sock, "launch", "inst1", "--iso", writeISO(t))

	for viewer, want := range map[string]string{tiger: `^127\.0\.0\.1::\d+$`, virt: `^vnc://127\.0\.0\.1:\d+$`} {
		vncViewers = []string{viewer}
		os.Remove(out)
		r := cmd(t, sock, "console", "--vnc", "inst1")
		if r.err != nil {
			t.Fatalf("%s: %v", filepath.Base(viewer), r.err)
		}
		b, _ := os.ReadFile(out)
		if !regexp.MustCompile(want).MatchString(strings.TrimSpace(string(b))) {
			t.Errorf("%s was given %q, want %s", filepath.Base(viewer), b, want)
		}
	}
}

func TestConsoleVNCErrorsComeBeforeAnyViewer(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "plain1", "--image", "debian-13")
	must(t, sock, "launch", "inst1", "--iso", writeISO(t), "--no-start")
	for name, tc := range map[string][2]string{
		"unknown": {"nope", "nope"}, "stopped": {"inst1", "not running"}, "no display": {"plain1", "vnc: true"},
	} {
		if r := cmd(t, sock, "console", "--vnc", tc[0]); r.err == nil || !strings.Contains(r.err.Error(), tc[1]) {
			t.Errorf("%s: %v", name, r.err)
		}
	}
}

// writeISO makes a file that passes for an install ISO: the fake backend only checks the spec.
func writeISO(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "debian.iso")
	if err := os.WriteFile(p, []byte("iso"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLaunchVNCGivesAnImageVMADisplay(t *testing.T) {
	old := vncViewers
	vncViewers = []string{"no-such-viewer-for-bunk-tests"}
	defer func() { vncViewers = old }()
	sock, _ := daemon(t)
	must(t, sock, "launch", "web1", "--image", "debian-13", "--vnc")
	if info := must(t, sock, "info", "web1"); !strings.Contains(info, "vnc: true") {
		t.Fatalf("info:\n%s", info)
	}
	stderr, done, cancel := consoleVNCRun(t, sock, "web1")
	waitFor(t, func() bool { return portRe.MatchString(stderr()) })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
}

func TestConsoleWebPrintsTheURL(t *testing.T) {
	sock, b := daemon(t)
	must(t, sock, "launch", "inst1", "--iso", writeISO(t))
	r := cmd(t, sock, "console", "--web", "--ttl", "20m", "inst1")
	if r.err != nil || r.out != apitest.FakeWebURL+"\n" {
		t.Fatalf("out %q err %v", r.out, r.err)
	}
	// The address alone is on stdout (for scripts); how to use it is on stderr.
	if !strings.Contains(r.errOut, "browser") || !strings.Contains(r.errOut, "do not share") {
		t.Errorf("stderr = %q", r.errOut)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "OpenVNCWeb inst1 ttl=20m0s" {
		t.Errorf("calls = %v", calls)
	}
	if r := cmd(t, sock, "console", "--web", "--vnc", "inst1"); r.err == nil || !strings.Contains(r.err.Error(), "exclusive") {
		t.Errorf("both flags: %v", r.err)
	}
	must(t, sock, "launch", "plain1", "--image", "debian-13")
	if r := cmd(t, sock, "console", "--web", "plain1"); r.err == nil || !strings.Contains(r.err.Error(), "vnc: true") {
		t.Errorf("no display: %v", r.err)
	}
}
