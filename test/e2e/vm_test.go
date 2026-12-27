//go:build e2e

package e2e

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/vm"
)

// sshKey makes a key pair and returns the private key's path.
func sshKey(t testing.TB) string {
	t.Helper()
	dir := scratch(t)
	// SELinux confines ssh-keygen: it may not write into just any directory of root's.
	sh(t, "chcon", "-t", "ssh_home_t", dir)
	key := filepath.Join(dir, "id_ed25519")
	sh(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	return key
}

// attached runs bn with a standard input that stays open, for the console.
type attached struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan error

	mu  sync.Mutex
	out strings.Builder
}

func (a *attached) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.out.Write(p)
}

func (a *attached) output() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.out.String()
}

func attach(t testing.TB, args ...string) *attached {
	t.Helper()
	record(args)
	a := &attached{cmd: exec.Command("bn", args...), done: make(chan error, 1)}
	a.cmd.Stdout, a.cmd.Stderr = a, a
	var err error
	if a.stdin, err = a.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := a.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { a.done <- a.cmd.Wait() }()
	t.Cleanup(func() { a.cmd.Process.Kill() })
	return a
}

func (a *attached) send(t testing.TB, s string) {
	t.Helper()
	if _, err := io.WriteString(a.stdin, s); err != nil {
		t.Fatalf("console input: %v\n%s", err, a.output())
	}
}

// expect waits until the output contains want.
func (a *attached) expect(t testing.TB, timeout time.Duration, want string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(a.output(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("the console did not show %q within %s:\n%s", want, timeout, a.output())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// detach presses Ctrl-] and waits for bn to end.
func (a *attached) detach(t testing.TB) {
	t.Helper()
	a.send(t, "\x1d")
	select {
	case err := <-a.done:
		if err != nil {
			t.Fatalf("console: %v\n%s", err, a.output())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the console did not detach:\n%s", a.output())
	}
}

func testVM(t *testing.T) {
	ensureImage(t, "debian-13")
	key := sshKey(t)
	userData := write(t, filepath.Join(scratch(t), "user-data"), "#cloud-config\nwrite_files:\n  - path: /etc/e2e-marker\n    content: from-user-data\n")
	cleanup(t, "vm1")

	out := bn(t, "launch", "vm1", "--image", "debian-13", "--cpus", "2", "--memory", "2GiB", "--disk", "8GiB", "--agent",
		"--ssh-key", key+".pub", "--user-data", userData, "--wait")
	contains(t, "launch", out, "created", "started")
	waitAgent(t, "vm1")

	t.Run("inspect", func(t *testing.T) {
		contains(t, "list", bn(t, "list"), "NAME", "vm1", "running")
		contains(t, "ls -o wide", bn(t, "ls", "-o", "wide"), "SOURCE", "debian-13")
		var all []vm.Info
		if out := bn(t, "list", "--output", "json"); json.Unmarshal([]byte(out), &all) != nil || len(all) == 0 {
			t.Errorf("list -o json: %s", out)
		}
		contains(t, "list -o yaml", bn(t, "list", "-o", "yaml"), "name: vm1")
		contains(t, "info", bn(t, "info", "vm1"), "name: vm1", "state: running")
		contains(t, "info -o text", bn(t, "info", "vm1", "-o", "text"), "vm1", "debian-13")
		contains(t, "info --output yaml", bn(t, "info", "vm1", "--output", "yaml"), "state: running")
		i := info(t, "vm1")
		if i.CPUs != 2 || i.Memory.String() != "2GiB" || i.Disk.String() != "8GiB" || !strings.HasPrefix(i.IP, "10.88.0.") {
			t.Errorf("info: cpus %d memory %s disk %s ip %s", i.CPUs, i.Memory, i.Disk, i.IP)
		}
		contains(t, "status", bn(t, "status"), "1 running")
		contains(t, "network list", bn(t, "network", "list"), "default")
		if got := guest(t, "vm1", "nproc; cat /etc/e2e-marker"); got != "2\nfrom-user-data" {
			t.Errorf("in the guest: %q", got)
		}
		if got := guest(t, "vm1", "df -B1G --output=size / | tail -1"); strings.TrimSpace(got) < "6" {
			t.Errorf("the root file system did not grow with --disk: %s GiB", got)
		}
	})

	t.Run("exec", func(t *testing.T) {
		if got := bn(t, "exec", "vm1", "--", "id", "-un"); got != "root\n" {
			t.Errorf("exec runs as %q", got)
		}
		if got := bn(t, "exec", "--user", "debian", "vm1", "id", "-un"); got != "debian\n" {
			t.Errorf("exec --user: %q", got)
		}
		if got := bn(t, "exec", "-u", "debian", "-w", "/etc", "vm1", "pwd"); got != "/etc\n" {
			t.Errorf("exec -w: %q", got)
		}
		if got := bn(t, "exec", "--cwd", "/var", "--env", "A=1", "-e", "B=two words", "vm1", "sh", "-c", `pwd; echo "$A/$B"`); got != "/var\n1/two words\n" {
			t.Errorf("exec --cwd --env: %q", got)
		}
		if r := bnRun(t, time.Minute, "", "exec", "vm1", "sh", "-c", "echo out; echo err >&2; exit 7"); r.code != 7 || r.stdout != "out\n" || r.stderr != "err\n" {
			t.Errorf("exit status and streams: %s", r)
		}
		if r := bnRun(t, time.Minute, "over stdin\n", "exec", "-T", "vm1", "cat"); r.code != 0 || r.stdout != "over stdin\n" {
			t.Errorf("exec -T with input: %s", r)
		}
		if r := bnRun(t, time.Minute, "", "exec", "--no-tty", "vm1", "tty"); r.code == 0 {
			t.Errorf("--no-tty gave a terminal: %s", r)
		}
		contains(t, "exec -t", bn(t, "exec", "-t", "vm1", "tty"), "/dev/pts/")
		contains(t, "exec --tty", bn(t, "exec", "--tty", "vm1", "tty"), "/dev/pts/")
		bnFail(t, "exclusive", "exec", "--tty", "--no-tty", "vm1", "true")
	})

	t.Run("ssh", func(t *testing.T) {
		bn(t, "wait", "vm1", "--ssh", "--timeout", "5m")
		if got := bn(t, "ssh", "--identity", key, "vm1", "--", "id", "-un"); got != "debian\n" {
			t.Errorf("ssh logs in as %q", got)
		}
		if got := bn(t, "ssh", "-i", key, "-l", "debian", "vm1", "--", "echo", "hi"); got != "hi\n" {
			t.Errorf("ssh -l: %q", got)
		}
		if got := bn(t, "ssh", "-i", key, "--user", "debian", "vm1", "--", "echo", "hi"); got != "hi\n" {
			t.Errorf("ssh --user: %q", got)
		}
		// Strict: the host key is not known and nobody is there to accept it.
		bnFail(t, "verification failed", "ssh", "--strict", "-i", key, "vm1", "--", "true")
	})

	t.Run("logs and console", func(t *testing.T) {
		contains(t, "logs", bn(t, "logs", "vm1"), "Linux version")
		if got := strings.Count(bn(t, "logs", "--tail", "5", "vm1"), "\n"); got < 1 || got > 5 {
			t.Errorf("logs --tail 5 printed %d lines", got)
		}
		c := attach(t, "console", "vm1")
		c.expect(t, time.Minute, "[connected to vm1")
		c.send(t, "\r")
		c.expect(t, time.Minute, "login:")
		c.detach(t)
		contains(t, "console", c.output(), "[detached]")

		c = attach(t, "console", "--no-history", "vm1")
		c.expect(t, time.Minute, "[connected to vm1")
		c.send(t, "\r")
		c.expect(t, time.Minute, "login:")
		c.detach(t)
		if strings.Contains(c.output(), "Linux version") {
			t.Error("--no-history showed the boot log")
		}
	})

	t.Run("top", func(t *testing.T) {
		var rows []struct {
			Name     string `json:"name"`
			CPUs     int    `json:"cpus"`
			MemBytes uint64 `json:"mem_bytes"`
		}
		out := bn(t, "top", "--once", "--json", "--interval", "1s", "--sort", "cpu")
		if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) == 0 || rows[0].Name != "vm1" || rows[0].MemBytes == 0 {
			t.Errorf("top --json: %v\n%s", err, out)
		}
		for _, by := range []string{"mem", "name"} {
			contains(t, "top --sort "+by, bn(t, "top", "--once", "--sort", by), "vm1")
		}
	})

	t.Run("stop, start and events", func(t *testing.T) {
		events, stopEvents := background(t, "events", "-o", "json")
		text, stopText := background(t, "events", "--output", "text")
		follow, stopFollow := background(t, "logs", "--follow", "vm1")
		time.Sleep(2 * time.Second) // nothing says when an event stream is listening

		out := bn(t, "stop", "vm1")
		if strings.Contains(out, "killed") || !strings.Contains(out, "stopped") {
			t.Errorf("a healthy guest did not shut down by itself: %s", out)
		}
		if s := info(t, "vm1").State; s != vm.StateStopped {
			t.Errorf("state after stop: %s", s)
		}
		eventually(t, time.Minute, "logs --follow shows the shutdown", func() error {
			if !strings.Contains(follow(), "Power down") && !strings.Contains(follow(), "reboot: ") {
				return errText("no power-down line")
			}
			return nil
		})
		bnFail(t, "not running", "ssh", "vm1")
		bn(t, "start", "vm1")
		bn(t, "exec", "--wait", "10m", "vm1", "true")
		for what, got := range map[string]func() string{"events -o json": events, "events": text} {
			eventually(t, time.Minute, what, func() error {
				for _, w := range []string{"vm1", "stopped", "started"} {
					if !strings.Contains(got(), w) {
						return errText("no " + w + " in: " + got())
					}
				}
				return nil
			})
		}
		stopEvents()
		stopText()
		stopFollow()
		followed, stopFollow := background(t, "logs", "-f", "vm1")
		eventually(t, time.Minute, "logs -f", func() error {
			if !strings.Contains(followed(), "Linux version") {
				return errText("nothing yet")
			}
			return nil
		})
		stopFollow()

		bnFail(t, "running", "delete", "--yes", "vm1")
		contains(t, "stop --force", bn(t, "stop", "--force", "vm1"), "stopped")
		bn(t, "start", "vm1")
		contains(t, "stop -f", bn(t, "stop", "-f", "vm1"), "stopped")
		contains(t, "delete", bn(t, "delete", "--yes", "vm1"), "deleted")
		bnFail(t, "not found", "info", "vm1")
		if _, err := os.Stat(filepath.Join(storage(t), "instances", "vm1")); !os.IsNotExist(err) {
			t.Errorf("the deleted instance left its directory: %v", err)
		}
	})
}

type errText string

func (e errText) Error() string { return string(e) }
