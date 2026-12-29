//go:build e2e

// Package e2e drives an installed baryon through its command line on a real host, as its owner would: nothing is faked and
// nothing is skipped. test/quarkos runs it inside a quarkos machine; it expects the setup that test/quarkos/guest.sh makes
// (daemon installed and running, the networks and image sources of the tests configured, a certificate for the local image
// server trusted by the host).
//
// E2E_MODE is "user" (default) or "root", E2E_DATA holds what guest.sh prepared (pki/, alpine.iso).
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/vm"
)

var (
	userMode = os.Getenv("E2E_MODE") != "root"
	dataDir  = envOr("E2E_DATA", "/var/lib/baryon-e2e")

	invocationsMu sync.Mutex
	invocations   [][]string
)

const (
	busybox     = "quay.io/libpod/busybox:latest"
	stopTimeout = 60 * time.Second // daemon.stop_timeout in the configuration guest.sh writes
)

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func TestE2E(t *testing.T) {
	// The root daemon gets the groups where its behaviour or its host setup differs; a user's gets every feature.
	const both, user, root = "both", "user", "root"
	groups := []struct {
		name, in string
		run      func(*testing.T)
	}{
		{"cli", both, testCLI},
		{"images", both, testImages},
		{"vm", both, testVM},
		{"hardware", user, testHardware},
		{"firmware", user, testFirmware},
		{"microvm", both, testMicroVM},
		{"container", both, testContainer},
		{"network", both, testNetwork},
		{"apply", both, testApply},
		{"daemon", user, testDaemon},
		{"desktop", user, testDesktop},
		{"rootful", root, testRootOnly},
	}
	mode := user
	if !userMode {
		mode = root
	}
	for _, g := range groups {
		if g.in == both || g.in == mode {
			t.Run(g.name, g.run)
		}
	}
	// Only a run of everything can say what was never run.
	if f := flag.Lookup("test.run"); userMode && (f == nil || f.Value.String() == "" || f.Value.String() == "^TestE2E$") {
		t.Run("coverage", testCoverage)
	}
}

type result struct {
	stdout, stderr string
	code           int
}

func (r result) String() string {
	return "exit " + itoa(r.code) + "\nstdout: " + r.stdout + "\nstderr: " + r.stderr
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// run runs a host command to its end. Only a command that could not run or did not end fails the test here.
func run(t testing.TB, timeout time.Duration, stdin, name string, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 10 * time.Second
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	r := result{stdout: out.String(), stderr: errb.String()}
	if ctx.Err() != nil {
		t.Fatalf("%s %s: not done after %s\n%s", name, strings.Join(args, " "), timeout, r)
	}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		r.code = ee.ExitCode()
	case err != nil:
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, r)
	}
	return r
}

// sh runs a host command that has to succeed and returns what it printed.
func sh(t testing.TB, name string, args ...string) string {
	t.Helper()
	r := run(t, 10*time.Minute, "", name, args...)
	if r.code != 0 {
		t.Fatalf("%s %s: %s", name, strings.Join(args, " "), r)
	}
	return r.stdout
}

func record(args []string) {
	invocationsMu.Lock()
	defer invocationsMu.Unlock()
	invocations = append(invocations, slices.Clone(args))
}

// bnRun runs bn and leaves judging the result to the caller.
func bnRun(t testing.TB, timeout time.Duration, stdin string, args ...string) result {
	t.Helper()
	record(args)
	return run(t, timeout, stdin, "bn", args...)
}

// bn runs bn, expects success and returns its standard output.
func bn(t testing.TB, args ...string) string {
	t.Helper()
	r := bnRun(t, 20*time.Minute, "", args...)
	if r.code != 0 {
		t.Fatalf("bn %s: %s", strings.Join(args, " "), r)
	}
	return r.stdout
}

// bnFail runs bn and expects it to refuse, saying something that contains want.
func bnFail(t testing.TB, want string, args ...string) result {
	t.Helper()
	r := bnRun(t, 5*time.Minute, "", args...)
	if r.code == 0 {
		t.Fatalf("bn %s succeeded, but should have failed: %s", strings.Join(args, " "), r)
	}
	if !strings.Contains(r.stdout+r.stderr, want) {
		t.Fatalf("bn %s failed without saying %q: %s", strings.Join(args, " "), want, r)
	}
	return r
}

// background starts bn and returns what it has printed so far and a way to interrupt it. It is interrupted at the end of the
// test if the caller did not.
func background(t testing.TB, args ...string) (output func() string, stop func()) {
	t.Helper()
	record(args)
	var mu sync.Mutex
	var buf bytes.Buffer
	w := writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) })
	cmd := exec.Command("bn", args...)
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cmd.Process.Signal(os.Interrupt)
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				cmd.Process.Kill()
				t.Errorf("bn %s did not end when interrupted", strings.Join(args, " "))
				<-done
			}
		})
	}
	t.Cleanup(stop)
	return func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }, stop
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func eventually(t testing.TB, timeout time.Duration, what string, try func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := try()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not after %s: %v", what, timeout, err)
		}
		time.Sleep(2 * time.Second)
	}
}

func contains(t testing.TB, what, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s does not contain %q:\n%s", what, w, got)
		}
	}
}

// cleanup removes instances at the end of the test, after showing what they were doing if it failed.
func cleanup(t testing.TB, names ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, n := range names {
			if t.Failed() {
				diagnose(t, n)
			}
			// Not recorded as invocations: clean-up is not a test of anything.
			exec.Command("bn", "stop", "--force", n).Run()
			exec.Command("bn", "delete", "--yes", n).Run()
		}
	})
}

func diagnose(t testing.TB, name string) {
	show := func(cmd string, args ...string) {
		out, _ := exec.Command(cmd, args...).CombinedOutput()
		t.Logf("--- %s %s\n%s", cmd, strings.Join(args, " "), out)
	}
	show("bn", "info", name)
	show("bn", "logs", "--tail", "60", name)
	journal := []string{"--no-pager", "-n", "60", "-u", "baryon.service"}
	if userMode {
		journal = append(journal, "--user")
	}
	show("journalctl", journal...)
}

func info(t testing.TB, name string) vm.Info {
	t.Helper()
	var i vm.Info
	out := bn(t, "info", name, "-o", "json")
	if err := json.Unmarshal([]byte(out), &i); err != nil || i.Instance == nil {
		t.Fatalf("info %s: %v\n%s", name, err, out)
	}
	return i
}

// waitAgent waits for the guest agent, which cloud-init installs on the first boot, and for cloud-init to be done.
func waitAgent(t testing.TB, name string) {
	t.Helper()
	// bn waits at most 10m at a time, and a slow runner can still be installing packages then
	if bnRun(t, 20*time.Minute, "", "exec", "--wait", "10m", name, "true").code != 0 {
		bn(t, "exec", "--wait", "8m", name, "true")
	}
	// 2 is "done, with recoverable errors".
	if r := bnRun(t, 20*time.Minute, "", "exec", name, "sh", "-c", "command -v cloud-init >/dev/null || exit 0; cloud-init status --wait"); r.code != 0 && r.code != 2 {
		t.Fatalf("cloud-init in %s: %s", name, r)
	}
}

// guest runs a shell script in an instance, expects success and returns its output without the trailing newline.
func guest(t testing.TB, name, script string) string {
	t.Helper()
	return strings.TrimRight(bn(t, "exec", name, "sh", "-c", script), "\n")
}

func guestEventually(t testing.TB, timeout time.Duration, name, script string) {
	t.Helper()
	eventually(t, timeout, "in "+name+": "+script, func() error {
		if r := bnRun(t, 5*time.Minute, "", "exec", name, "sh", "-c", script); r.code != 0 {
			return errors.New(r.String())
		}
		return nil
	})
}

// httpGet returns the body served at url, once something answers there.
func httpGet(t testing.TB, url string) string {
	t.Helper()
	var body []byte
	c := &http.Client{Timeout: 5 * time.Second}
	eventually(t, 2*time.Minute, "GET "+url, func() error {
		res, err := c.Get(url)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return errors.New(res.Status)
		}
		body, err = io.ReadAll(res.Body)
		return err
	})
	return string(body)
}

// scratch is a directory under the home directory: a daemon and QEMU can read it, which /tmp does not promise.
func scratch(t testing.TB) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(home, "e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func write(t testing.TB, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// storage is where this mode's daemon keeps images and instances.
func storage(t testing.TB) string {
	t.Helper()
	if !userMode {
		return "/var/lib/baryon"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".local/share/baryon")
}
