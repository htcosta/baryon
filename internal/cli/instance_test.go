package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/api"
	"github.com/htcosta/baryon/internal/api/apitest"
	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/vm"
)

func shortSock(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if len(d) > 60 {
		var err error
		if d, err = os.MkdirTemp("/dev/shm", "bncli"); err != nil {
			t.Skip("no short dir for a unix socket")
		}
		t.Cleanup(func() { os.RemoveAll(d) })
	}
	return filepath.Join(d, "baryon.sock")
}

// daemon serves a fake backend on a socket and returns the socket path.
func daemon(t *testing.T) (string, *apitest.Backend) {
	t.Helper()
	sock := shortSock(t)
	l, err := api.Listen(sock, "")
	if err != nil {
		t.Fatal(err)
	}
	b := apitest.New()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { (&api.Server{Backend: b}).Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return sock, b
}

func runCtx(t *testing.T, ctx context.Context, o Options, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	o.Stdout, o.Stderr = &out, &errOut
	root := NewRoot(o)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	return result{out.String(), errOut.String(), err}
}

func cmd(t *testing.T, sock string, args ...string) result {
	t.Helper()
	return runCtx(t, context.Background(), Options{}, append([]string{"--socket", sock}, args...)...)
}

func TestLaunchFromImage(t *testing.T) {
	sock, b := daemon(t)
	r := cmd(t, sock, "launch", "web1", "--image", "debian-13", "--cpus", "2", "--memory", "2GiB", "--disk", "20GiB", "--linked", "--autostart")
	if r.err != nil || r.out != "web1: created\nweb1: started\n" {
		t.Fatalf("out=%q err=%v", r.out, r.err)
	}
	if calls := b.CallsSnapshot(); len(calls) != 2 || calls[0] != "Create web1" || calls[1] != "Start web1" {
		t.Errorf("calls = %v", calls)
	}
	c := client.New(sock)
	info, err := c.Get(context.Background(), "web1")
	if err != nil {
		t.Fatal(err)
	}
	if info.CPUs != 2 || info.Memory.String() != "2GiB" || info.Disk.String() != "20GiB" || info.Clone != "linked" || !info.Autostart || info.State != vm.StateRunning {
		t.Errorf("instance = %+v", info.Instance)
	}
}

func TestLaunchISOMakesPathsAbsolute(t *testing.T) {
	sock, _ := daemon(t)
	wd, _ := os.Getwd()
	r := cmd(t, sock, "launch", "inst1", "--iso", "relative/install.iso", "--no-start")
	if r.err != nil || r.out != "inst1: created\n" {
		t.Fatalf("out=%q err=%v", r.out, r.err)
	}
	info, _ := client.New(sock).Get(context.Background(), "inst1")
	if info.ISO != filepath.Join(wd, "relative/install.iso") || info.State != vm.StateStopped {
		t.Errorf("iso=%q state=%s: the daemon cannot resolve paths relative to the CLI's directory", info.ISO, info.State)
	}
}

func TestLaunchMicroVM(t *testing.T) {
	sock, _ := daemon(t)
	r := cmd(t, sock, "launch", "m1", "--image", "debian-13", "--microvm", "--kernel", "/k/vmlinuz", "--initrd", "/k/initrd", "--cmdline", "console=ttyS0", "--no-start")
	if r.err != nil {
		t.Fatal(r.err)
	}
	info, _ := client.New(sock).Get(context.Background(), "m1")
	if info.Kind != "microvm" || info.Kernel != "/k/vmlinuz" || info.Initrd != "/k/initrd" || info.Cmdline != "console=ttyS0" {
		t.Errorf("instance = %+v", info.Instance)
	}
}

func TestLaunchErrors(t *testing.T) {
	sock, b := daemon(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"bad memory":   {[]string{"launch", "a", "--image", "x", "--memory", "lots"}, "--memory"},
		"bad disk":     {[]string{"launch", "a", "--image", "x", "--disk", "-5"}, "--disk"},
		"no source":    {[]string{"launch", "a"}, "image or iso is required"},
		"invalid name": {[]string{"launch", "Bad Name", "--image", "x"}, "name"},
		"missing name": {[]string{"launch", "--image", "x"}, "accepts 1 arg"},
	} {
		if r := cmd(t, sock, tc.args...); r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, r.err, tc.want)
		}
	}
	for _, c := range b.CallsSnapshot() {
		if strings.Contains(c, "Start") {
			t.Errorf("a failed create must not start anything: %v", b.CallsSnapshot())
		}
	}
	// Size errors are caught before the daemon is contacted.
	if r := runCtx(t, context.Background(), Options{}, "--socket", "/nonexistent/x.sock", "launch", "a", "--image", "x", "--memory", "lots"); r.err == nil || !strings.Contains(r.err.Error(), "--memory") {
		t.Errorf("err = %v: flag errors should come first", r.err)
	}
}

func TestLaunchThatFailsToStartKeepsTheInstanceAndSaysSo(t *testing.T) {
	sock, b := daemon(t)
	b.StartErr = errors.New("could not initialize kvm")
	r := cmd(t, sock, "launch", "web1", "--image", "x")
	if r.out != "web1: created\n" {
		t.Errorf("out = %q: creation succeeded and should be reported", r.out)
	}
	_, hint, _ := explain(r.err)
	if r.err == nil || !strings.Contains(r.err.Error(), "was created but did not start") ||
		!strings.Contains(hint, "bn start web1") || !strings.Contains(r.err.Error(), "could not initialize kvm") {
		t.Errorf("err = %v, hint %q: the user needs to know the instance exists, how to retry and why it failed", r.err, hint)
	}
	if info, err := client.New(sock).Get(context.Background(), "web1"); err != nil || info.State != vm.StateStopped {
		t.Errorf("the created instance must remain: %+v, %v", info, err)
	}
	if r := cmd(t, sock, "launch", "web1", "--image", "x"); r.err == nil || !strings.Contains(r.err.Error(), "already exists") {
		t.Errorf("duplicate launch: %v", r.err)
	}
}

func TestListFormats(t *testing.T) {
	sock, _ := daemon(t)
	if r := cmd(t, sock, "list"); r.err != nil || strings.Count(r.out, "\n") != 1 || !strings.HasPrefix(r.out, "NAME") {
		t.Errorf("empty table: %q, %v", r.out, r.err)
	}
	if r := cmd(t, sock, "list", "-o", "json"); strings.TrimSpace(r.out) != "[]" {
		t.Errorf("empty json = %q", r.out)
	}
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--memory", "2GiB")
	cmd(t, sock, "launch", "inst1", "--iso", "/isos/debian.iso", "--no-start")

	r := cmd(t, sock, "list", "-o", "wide")
	for _, want := range []string{"web1", "vm", "running", "debian-13", "2GiB", "inst1", "stopped", "iso:debian.iso"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("table lacks %q:\n%s", want, r.out)
		}
	}
	var infos []map[string]any
	if r := cmd(t, sock, "list", "-o", "json"); json.Unmarshal([]byte(r.out), &infos) != nil || len(infos) != 2 {
		t.Errorf("json = %q", r.out)
	}
	if r := cmd(t, sock, "list", "-o", "yaml"); !strings.Contains(r.out, "name: web1") || !strings.Contains(r.out, "state: running") || !strings.Contains(r.out, "memory: 2GiB") {
		t.Errorf("yaml = %q", r.out)
	}
	if r := cmd(t, sock, "list", "-o", "xml"); r.err == nil {
		t.Error("unknown format must fail")
	}
}

func TestInfo(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--no-start")
	r := cmd(t, sock, "info", "web1")
	for _, want := range []string{"name: web1", "state: stopped", "image: debian-13", "mac: \"52:54:00:00:00:01\""} {
		if !strings.Contains(r.out, want) {
			t.Errorf("info lacks %q:\n%s", want, r.out)
		}
	}
	if r := cmd(t, sock, "info", "nope"); r.err == nil || !strings.Contains(r.err.Error(), "nope") {
		t.Errorf("err = %v", r.err)
	}
}

func TestStartStopDeleteSeveral(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "a", "--image", "x", "--no-start")
	cmd(t, sock, "launch", "b", "--image", "x", "--no-start")

	r := cmd(t, sock, "start", "a", "missing", "b")
	if r.out != "a: started\nb: started\n" || r.err == nil || !strings.Contains(r.err.Error(), "missing") {
		t.Errorf("a failure must not stop the others: out=%q err=%v", r.out, r.err)
	}
	if r := cmd(t, sock, "delete", "a"); r.err == nil || !strings.Contains(r.err.Error(), "stop a first") {
		t.Errorf("deleting a running instance: %v", r.err)
	}
	if r := cmd(t, sock, "stop", "a", "b"); r.out != "a: stopped\nb: stopped\n" || r.err != nil {
		t.Errorf("stop: out=%q err=%v", r.out, r.err)
	}
	if r := cmd(t, sock, "stop", "a"); r.err == nil || !strings.Contains(r.err.Error(), "not running") {
		t.Errorf("stopping a stopped instance: %v", r.err)
	}
	if r := cmd(t, sock, "rm", "a", "b"); r.out != "a: deleted\nb: deleted\n" || r.err != nil {
		t.Errorf("delete: out=%q err=%v", r.out, r.err)
	}
}

func TestStopSaysWhenTheGuestHadToBeKilled(t *testing.T) {
	sock, b := daemon(t)
	cmd(t, sock, "launch", "a", "--image", "x")
	b.KillOnStop = true
	if r := cmd(t, sock, "stop", "a"); !strings.Contains(r.out, "killed") {
		t.Errorf("out = %q: the user must learn that the shutdown was not clean", r.out)
	}
	cmd(t, sock, "start", "a")
	if r := cmd(t, sock, "stop", "--force", "a"); r.out != "a: stopped\n" {
		t.Errorf("a forced stop is not a surprise: %q", r.out)
	}
}

func TestEventsStreamUntilInterrupted(t *testing.T) {
	sock, b := daemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() {
		root := NewRoot(Options{Stdout: &lockedWriter{&mu, &out}, Stderr: &bytes.Buffer{}})
		root.SetArgs([]string{"--socket", sock, "events"})
		done <- root.ExecuteContext(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for b.Subscribers() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	b.Publish(vm.Event{Time: time.Now(), Instance: "web1", Type: "iso-ejected"})
	b.Publish(vm.Event{Time: time.Now(), Instance: "web1", Type: "stopped", Detail: "guest shut down"})
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return strings.Count(out.String(), "\n") >= 2 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("interrupting `bn events` is its normal end, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("events did not end after the interrupt")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(out.String(), "web1 iso-ejected\n") || !strings.Contains(out.String(), "web1 stopped guest shut down\n") {
		t.Errorf("out = %q", out.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNoDaemonGivesAHint(t *testing.T) {
	for _, args := range [][]string{{"list"}, {"info", "a"}, {"start", "a"}, {"stop", "a"}, {"delete", "a"}, {"launch", "a", "--image", "x"}, {"events"}} {
		r := runCtx(t, context.Background(), Options{}, append([]string{"--socket", filepath.Join(t.TempDir(), "none.sock")}, args...)...)
		if r.err == nil || !strings.Contains(r.err.Error(), "baryon daemon") {
			t.Errorf("%v: err = %v, want a hint to start the daemon", args, r.err)
		}
	}
}

func TestDaemonServesAndShutsDownCleanly(t *testing.T) {
	sock := shortSock(t)
	store := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	var logs bytes.Buffer
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() {
		root := NewRoot(Options{Version: "test", Stdout: &bytes.Buffer{}, Stderr: &lockedWriter{&mu, &logs}})
		root.SetArgs([]string{"--socket", sock, "--storage", store, "daemon"})
		done <- root.ExecuteContext(ctx)
	}()

	c := client.New(sock)
	if err := c.WaitReady(context.Background(), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if v, err := c.Version(context.Background()); err != nil || v != "test" {
		t.Errorf("Version = %q, %v", v, err)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o660 {
		t.Errorf("socket: %v %v", fi, err)
	}
	if all, err := c.List(context.Background()); err != nil || len(all) != 0 {
		t.Errorf("List = %v, %v", all, err)
	}

	// A second daemon must not take over a live socket: it is refused by the lock before it touches anything.
	r := runCtx(t, context.Background(), Options{Version: "test"}, "--socket", sock, "--storage", store, "daemon")
	if r.err == nil || !strings.Contains(r.err.Error(), "another baryon daemon is already running") {
		t.Errorf("second daemon: %v", r.err)
	}
	if _, err := c.Version(context.Background()); err != nil {
		t.Errorf("the first daemon was disturbed by the second: %v", err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("daemon exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not exit after its context was canceled")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Error("the socket file must be removed on exit")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(logs.String(), "listening on") || !strings.Contains(logs.String(), "bye") {
		t.Errorf("daemon log = %q", logs.String())
	}
}

func TestSetChangesResources(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "web1", "--image", "debian-13", "--no-start")
	if out := must(t, sock, "set", "web1", "--cpus", "4", "--memory", "2GiB"); !strings.Contains(out, "changed cpus, memory") {
		t.Errorf("set: %q", out)
	}
	if info, _ := client.New(sock).Get(context.Background(), "web1"); info.CPUs != 4 || info.Memory != 2*instance.GiB {
		t.Errorf("the record has %d cpus and %s", info.CPUs, info.Memory)
	}
	if out := must(t, sock, "set", "web1", "--cpus", "4"); !strings.Contains(out, "unchanged") {
		t.Errorf("again: %q", out)
	}
	for name, args := range map[string][]string{
		"nothing given": {"set", "web1"},
		"bad size":      {"set", "web1", "--memory", "lots"},
		"unknown":       {"set", "nope", "--cpus", "2"},
	} {
		if r := cmd(t, sock, args...); r.err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestDiskAndNICCommandsEditTheInstance(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "web1", "--image", "debian-13", "--no-start")
	if out := must(t, sock, "disk", "add", "web1", "data", "--size", "50GiB"); !strings.Contains(out, "changed disks") {
		t.Errorf("add: %q", out)
	}
	must(t, sock, "disk", "add", "web1", "backup", "--path", "/dev/vg0/backup", "--read-only")
	list := must(t, sock, "disk", "list", "web1")
	for _, want := range []string{"data", "50GiB", "backup", "/dev/vg0/backup", "ro"} {
		if !strings.Contains(list, want) {
			t.Errorf("disk list lacks %q:\n%s", want, list)
		}
	}
	if r := cmd(t, sock, "disk", "add", "web1", "data", "--size", "1GiB"); r.err == nil || !strings.Contains(r.err.Error(), "already has") {
		t.Errorf("a second disk with the same name: %v", r.err)
	}
	if r := cmd(t, sock, "disk", "add", "web1", "nosize"); r.err == nil {
		t.Error("a disk with neither size nor path")
	}
	must(t, sock, "disk", "grow", "web1", "data", "100GiB")
	if r := cmd(t, sock, "disk", "grow", "web1", "backup", "1GiB"); r.err == nil || !strings.Contains(r.err.Error(), "resize it yourself") {
		t.Errorf("growing an existing device: %v", r.err)
	}
	must(t, sock, "disk", "rm", "web1", "backup")
	if r := cmd(t, sock, "disk", "rm", "web1", "backup"); r.err == nil {
		t.Error("removing a disk twice")
	}

	must(t, sock, "nic", "add", "web1", "--network", "lab")
	if r := cmd(t, sock, "nic", "add", "web1", "--network", "lab"); r.err == nil || !strings.Contains(r.err.Error(), "already has an interface") {
		t.Errorf("the same network twice: %v", r.err)
	}
	if r := cmd(t, sock, "nic", "add", "web1"); r.err == nil {
		t.Error("--network is required")
	}
	if out := must(t, sock, "nic", "list", "web1"); !strings.Contains(out, "lab") || !strings.Contains(out, "PRIMARY") {
		t.Errorf("nic list: %q", out)
	}
	must(t, sock, "nic", "rm", "web1", "--network", "lab")
	info, _ := client.New(sock).Get(context.Background(), "web1")
	if len(info.NICs) != 0 || len(info.Disks) != 1 || info.Disks[0].Name != "data" || info.Disks[0].Size != 100*instance.GiB {
		t.Errorf("the record: disks %+v nics %+v", info.Disks, info.NICs)
	}
}

func TestSnapshotCommands(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "web1", "--image", "debian-13", "--no-start")
	if out := must(t, sock, "snapshot", "create", "web1", "s1", "--comment", "before the upgrade"); !strings.Contains(out, "snapshot s1 taken (disks)") {
		t.Errorf("create: %q", out)
	}
	must(t, sock, "start", "web1")
	if out := must(t, sock, "snap", "create", "web1", "s2"); !strings.Contains(out, "disks and memory") {
		t.Errorf("a running instance's snapshot holds memory: %q", out)
	}
	list := must(t, sock, "snapshot", "list", "web1")
	for _, want := range []string{"SNAPSHOT", "s1", "before the upgrade", "s2", "yes", "no"} {
		if !strings.Contains(list, want) {
			t.Errorf("list lacks %q:\n%s", want, list)
		}
	}
	if r := cmd(t, sock, "snapshot", "create", "web1", "s1"); r.err == nil {
		t.Error("a duplicate name")
	}
	if out := must(t, sock, "snapshot", "restore", "web1", "s2", "--disk-only"); !strings.Contains(out, "restored s2") {
		t.Errorf("restore: %q", out)
	}
	if r := cmd(t, sock, "snapshot", "restore", "web1", "nope"); r.err == nil {
		t.Error("an unknown snapshot")
	}
	must(t, sock, "snapshot", "delete", "web1", "s1")
	if list := must(t, sock, "snapshot", "list", "web1"); strings.Contains(list, "s1 ") {
		t.Errorf("s1 is still listed:\n%s", list)
	}
}
