package cli

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// clipboardEnv stands in for both ends: a fake wl-paste and wl-copy that keep "the clipboard" of the host and of the guest in
// two files, a Wayland socket for the guest's session, and the host's own WAYLAND_DISPLAY. The guest is a process of this machine,
// as in the other exec tests.
type clipboardEnv struct {
	host, guest string // files holding each clipboard
	bin         string
	user        string
	sock        string
	rt          string
	listener    net.Listener
}

func newClipboardEnv(t *testing.T) *clipboardEnv {
	t.Helper()
	dir := t.TempDir()
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	e := &clipboardEnv{host: filepath.Join(dir, "host.clip"), guest: filepath.Join(dir, "guest.clip"), bin: filepath.Join(dir, "bin"), user: u.Username}
	os.MkdirAll(e.bin, 0o755)
	// which clipboard a tool touches depends on where it runs: the guest side sets XDG_RUNTIME_DIR, the host does not
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(e.bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// the guest side finds its session socket and exports WAYLAND_DISPLAY=wayland-9; the host side has no such variable
	clip := `if [ "$WAYLAND_DISPLAY" = wayland-9 ]; then f=` + e.guest + `; else f=` + e.host + `; fi`
	script("wl-paste", clip+"\n[ -s \"$f\" ] || { echo 'Nothing is copied' >&2; exit 1; }\ncat \"$f\"\n")
	// like the real one: read everything, leave a process behind that holds the output open, and end
	pidfile := filepath.Join(dir, "leftover.pid")
	script("wl-copy", clip+"\ncat > \"$f\"\nsleep 15 &\necho $! > "+pidfile+"\nexit 0\n")
	t.Cleanup(func() { // the process wl-copy leaves behind, which the test does not need to wait for
		if b, err := os.ReadFile(pidfile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	t.Setenv("PATH", e.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	guestEnv = []string{"PATH=" + os.Getenv("PATH")}
	t.Cleanup(func() { guestEnv = nil })
	t.Setenv("WAYLAND_DISPLAY", "") // so that the guest has to find its own
	old := waylandDisplay
	waylandDisplay = func() string { return "wayland-host" }
	t.Cleanup(func() { waylandDisplay = old })
	// the guest's session: a socket named wayland-N in its runtime directory
	rt, err := os.MkdirTemp("", "baryonrt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rt) })
	l, err := net.Listen("unix", filepath.Join(rt, "wayland-9"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	e.rt = rt
	e.sock = filepath.Join(rt, "wayland-9")
	e.listener = l
	return e
}

func clipRun(t *testing.T, sock string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var o, e bytes.Buffer
	root := NewRoot(Options{Stdin: strings.NewReader(""), Stdout: &o, Stderr: &e})
	root.SetArgs(append([]string{"--socket", sock, "clipboard"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = root.ExecuteContext(ctx)
	return o.String(), e.String(), err
}

func (e *clipboardEnv) write(t *testing.T, file, text string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *clipboardEnv) read(file string) string {
	b, _ := os.ReadFile(file)
	return string(b)
}

func TestSendPutsTheHostClipboardOnTheGuestsAndEndsAtOnce(t *testing.T) {
	e := newClipboardEnv(t)
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	e.write(t, e.host, "ls -la\nsecond line")
	start := time.Now()
	_, errOut, err := clipRun(t, sock, "send", "--user", e.user, "--runtime-dir", e.rt, "web1")
	if err != nil {
		t.Fatalf("%v (%s)", err, errOut)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s: wl-copy leaves a process behind, which must not hold the command up", d)
	}
	if got := e.read(e.guest); got != "ls -la\nsecond line" {
		t.Errorf("the guest's clipboard is %q", got)
	}
	if !strings.Contains(errOut, "18 bytes") {
		t.Errorf("stderr = %q", errOut)
	}
}

func TestGetPutsTheGuestsClipboardOnTheHostsOrOnStdout(t *testing.T) {
	e := newClipboardEnv(t)
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	e.write(t, e.guest, "from the guest")
	e.write(t, e.host, "mine")

	out, _, err := clipRun(t, sock, "get", "--stdout", "--user", e.user, "--runtime-dir", e.rt, "web1")
	if err != nil || out != "from the guest" || e.read(e.host) != "mine" {
		t.Fatalf("--stdout: %q %v, host clipboard %q: it must not be touched", out, err, e.read(e.host))
	}
	start := time.Now()
	_, errOut, err := clipRun(t, sock, "get", "--user", e.user, "--runtime-dir", e.rt, "web1")
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("get took %s: the process wl-copy leaves behind held the command up", d)
	}
	if err != nil || e.read(e.host) != "from the guest" || !strings.Contains(errOut, "14 bytes") {
		t.Fatalf("get: %v, host clipboard %q, stderr %q", err, e.read(e.host), errOut)
	}
}

func TestClipboardRefusesWhatIsNotAShortText(t *testing.T) {
	e := newClipboardEnv(t)
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	for name, tc := range map[string]struct{ content, want string }{
		"empty":  {"", "Nothing is copied"},
		"binary": {"abc\x00def", "does not hold text"},
		"large":  {strings.Repeat("x", maxClipboard+1), "more than 1024 KiB"},
	} {
		e.write(t, e.host, tc.content)
		e.write(t, e.guest, "untouched")
		if _, _, err := clipRun(t, sock, "send", "--user", e.user, "--runtime-dir", e.rt, "web1"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if e.read(e.guest) != "untouched" {
			t.Errorf("%s: the guest's clipboard changed", name)
		}
	}
	e.write(t, e.guest, strings.Repeat("y", maxClipboard+5))
	e.write(t, e.host, "mine")
	if _, _, err := clipRun(t, sock, "get", "--user", e.user, "--runtime-dir", e.rt, "web1"); err == nil || !strings.Contains(err.Error(), "more than 1024 KiB") || e.read(e.host) != "mine" {
		t.Errorf("a large guest clipboard: %v, host %q", err, e.read(e.host))
	}
}

func TestClipboardSaysWhatIsMissing(t *testing.T) {
	e := newClipboardEnv(t)
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	e.write(t, e.host, "x")

	e.listener.Close()
	os.Remove(e.sock) // nobody is logged in to the desktop
	if _, _, err := clipRun(t, sock, "send", "--user", e.user, "--runtime-dir", e.rt, "web1"); err == nil || !strings.Contains(err.Error(), "no Wayland session") {
		t.Errorf("no session: %v", err)
	}
	os.Remove(filepath.Join(e.bin, "wl-copy"))
	waylandDisplay = func() string { return "" }
	if _, _, err := clipRun(t, sock, "send", "--user", e.user, "--runtime-dir", e.rt, "web1"); err == nil || !strings.Contains(err.Error(), "not a Wayland session") {
		t.Errorf("host without Wayland: %v", err)
	}
	if _, _, err := clipRun(t, sock, "send", "--user", e.user, "--runtime-dir", e.rt, "nope"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("unknown instance: %v", err)
	}
}

func TestClipboardIsForRunningVMs(t *testing.T) {
	newClipboardEnv(t)
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	if _, _, err := clipRun(t, sock, "get", "c1"); err == nil || !strings.Contains(err.Error(), "container") {
		t.Errorf("container: %v", err)
	}
	cmd(t, sock, "launch", "v1", "--image", "debian-13", "--agent", "--no-start")
	if _, _, err := clipRun(t, sock, "get", "v1"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("stopped VM: %v", err)
	}
}
