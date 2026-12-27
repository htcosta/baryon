package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// execRun runs `bn exec` against the fake daemon and returns what it printed and how it ended.
func execRun(t *testing.T, sock string, stdin io.Reader, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	var o, e bytes.Buffer
	root := NewRoot(Options{Stdin: stdin, Stdout: &o, Stderr: &e})
	root.SetArgs(append([]string{"--socket", sock, "exec"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = root.ExecuteContext(ctx)
	return o.String(), e.String(), err
}

func launchAgent(t *testing.T, sock, name string) {
	t.Helper()
	cmd(t, sock, "launch", name, "--image", "debian-13", "--agent")
}

func exitCode(err error) int {
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	if err == nil {
		return 0
	}
	return -1
}

func TestExecPrintsOutputAndPassesStatusOn(t *testing.T) {
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	out, errOut, err := execRun(t, sock, nil, "web1", "echo", "hello", "world")
	if err != nil || out != "hello world\n" || errOut != "" {
		t.Fatalf("got %q %q %v", out, errOut, err)
	}
	out, errOut, err = execRun(t, sock, nil, "web1", "sh", "-c", "echo out; echo err >&2; exit 5")
	if exitCode(err) != 5 || out != "out\n" || errOut != "err\n" {
		t.Fatalf("got %q %q %v", out, errOut, err)
	}
	if err.Error() != "exit status 5" {
		t.Errorf("message = %q", err)
	}
}

func TestExecFlagsAfterTheNameBelongToTheCommand(t *testing.T) {
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	// Without this, -n would be taken by baryon (and fail as an unknown flag).
	out, _, err := execRun(t, sock, nil, "web1", "echo", "-n", "x")
	if err != nil || out != "x" {
		t.Fatalf("got %q %v", out, err)
	}
	out, _, err = execRun(t, sock, nil, "web1", "--", "echo", "-n", "y") // a leading -- is allowed and not part of the command
	if err != nil || out != "y" {
		t.Fatalf("got %q %v", out, err)
	}
}

func TestExecEnvironmentWorkingDirectoryAndStdin(t *testing.T) {
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	dir := t.TempDir()
	out, _, err := execRun(t, sock, nil, "-e", "FOO=bar baz", "-e", "N=1", "--cwd", dir, "web1", "sh", "-c", `echo "$FOO/$N"; pwd`)
	if err != nil || !strings.HasPrefix(out, "bar baz/1\n") || !strings.HasSuffix(strings.TrimSpace(out), filepath.Base(dir)) {
		t.Fatalf("got %q %v", out, err)
	}
	out, _, err = execRun(t, sock, strings.NewReader("piped in\n"), "web1", "cat")
	if err != nil || out != "piped in\n" {
		t.Fatalf("stdin: got %q %v", out, err)
	}
}

func TestExecWithoutANewlineAtTheEndOfInput(t *testing.T) {
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	out, _, err := execRun(t, sock, strings.NewReader("no newline"), "web1", "cat")
	if err != nil || out != "no newline" {
		t.Fatalf("got %q %v", out, err)
	}
}

func TestExecErrors(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "plain1", "--image", "debian-13")
	cmd(t, sock, "launch", "off1", "--image", "debian-13", "--agent", "--no-start")
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"unknown":      {[]string{"nope", "true"}, "nope"},
		"stopped":      {[]string{"off1", "true"}, "not running"},
		"no agent":     {[]string{"plain1", "true"}, "agent: true"},
		"both ttys":    {[]string{"-t", "-T", "plain1", "true"}, "exclusive"},
		"bad env":      {[]string{"-e", "NOEQUALS", "plain1", "true"}, "KEY=value"},
		"relative cwd": {[]string{"--cwd", "tmp", "plain1", "true"}, "absolute"},
		"no name":      {nil, "requires at least 1 arg"},
	} {
		_, _, err := execRun(t, sock, nil, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

func TestExecWaitIsPassedToTheDaemon(t *testing.T) {
	sock, b := daemon(t)
	launchAgent(t, sock, "web1")
	if _, _, err := execRun(t, sock, nil, "--wait", "90s", "web1", "true"); err != nil {
		t.Fatal(err)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "DialAgent web1 wait=1m30s" {
		t.Errorf("calls = %v", calls)
	}
}

func TestExecForwardsSignalsToTheCommand(t *testing.T) {
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	done := make(chan error, 1)
	var out string
	go func() {
		var err error
		out, _, err = execRun(t, sock, nil, "web1", "sh", "-c", `trap 'echo got-term; exit 9' TERM; echo ready; while :; do sleep 0.1; done`)
		done <- err
	}()
	time.Sleep(1500 * time.Millisecond)
	syscall.Kill(os.Getpid(), syscall.SIGTERM) // sent to baryon, which passes it on
	select {
	case err := <-done:
		if exitCode(err) != 9 || !strings.Contains(out, "got-term") {
			t.Fatalf("got %q %v", out, err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the signal did not reach the command")
	}
}

// The whole command on a real terminal: raw mode, the terminal's size, resizes, Ctrl-C as a key
// for the guest's line discipline, the exit status, and the terminal left as it was found.
func TestExecOnARealTerminal(t *testing.T) {
	sock, _ := daemon(t)
	launchAgent(t, sock, "web1")
	master, slave := openPTY(t)
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 100}); err != nil {
		t.Fatal(err)
	}
	before, _ := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	t.Setenv("TERM", "vt100")

	done := make(chan error, 1)
	go func() {
		root := NewRoot(Options{Stdin: slave, Stdout: slave, Stderr: &bytes.Buffer{}})
		root.SetArgs([]string{"--socket", sock, "exec", "web1", "sh"})
		done <- root.ExecuteContext(context.Background())
	}()

	var seen strings.Builder
	readUntil := func(want string) {
		t.Helper()
		buf := make([]byte, 1024)
		deadline := time.Now().Add(10 * time.Second)
		for !strings.Contains(seen.String(), want) {
			master.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, _ := master.Read(buf)
			seen.Write(buf[:n])
			if time.Now().After(deadline) {
				t.Fatalf("terminal shows %q, want %q", seen.String(), want)
			}
		}
	}
	master.Write([]byte("echo term=$TERM; stty size\n"))
	readUntil("term=vt100")
	readUntil("30 100")

	// The user resizes the window: the guest's terminal follows.
	unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 41, Col: 123})
	syscall.Kill(os.Getpid(), syscall.SIGWINCH)
	time.Sleep(300 * time.Millisecond)
	master.Write([]byte("stty size\n"))
	readUntil("41 123")

	// Ctrl-C is a key for the guest, not a signal for baryon: it interrupts the guest's foreground command.
	master.Write([]byte("sleep 60\n"))
	time.Sleep(500 * time.Millisecond)
	master.Write([]byte{0x03})
	time.Sleep(200 * time.Millisecond)
	master.Write([]byte("echo status-$?\n"))
	readUntil("status-130")

	master.Write([]byte("exit 7\n"))
	select {
	case err := <-done:
		if exitCode(err) != 7 {
			t.Errorf("err = %v, want exit status 7", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the shell did not end the session")
	}
	after, _ := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if *after != *before {
		t.Errorf("the terminal was left in raw mode")
	}
}
