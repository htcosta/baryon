package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/engine/enginetest"
)

// must runs a command that has to succeed and returns what it printed.
func must(t *testing.T, sock string, args ...string) string {
	t.Helper()
	r := cmd(t, sock, args...)
	if r.err != nil {
		t.Fatalf("bunk %s: %v", strings.Join(args, " "), r.err)
	}
	return r.out
}

func TestLaunchAContainer(t *testing.T) {
	sock, _ := daemon(t)
	out := must(t, sock, "launch", "c1", "--container", "--image", "docker.io/library/alpine:3", "-e", "A=b", "-e", "C=d e", "--", "sleep", "3600", "-x")
	if !strings.Contains(out, "c1: created") || !strings.Contains(out, "c1: started") {
		t.Fatalf("out = %q", out)
	}
	info := must(t, sock, "info", "c1")
	for _, want := range []string{"kind: container", "image: docker.io/library/alpine:3", "- sleep", "- \"3600\"", "- -x", "- A=b", "- C=d e", "network: engine"} {
		if !strings.Contains(info, want) {
			t.Errorf("info lacks %q:\n%s", want, info)
		}
	}
	if strings.Contains(info, "cpus:") || strings.Contains(info, "memory:") {
		t.Errorf("a container without limits was given some:\n%s", info)
	}
}

func TestListShowsNoLimitAsADash(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	must(t, sock, "launch", "c2", "--container", "--image", "alpine:3", "--cpus", "2", "--memory", "256MiB")
	must(t, sock, "launch", "v1", "--image", "debian-13")
	out := must(t, sock, "list")
	rows := map[string][]string{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		f := strings.Fields(l)
		rows[f[0]] = f
	}
	last2 := func(n string) string { f := rows[n]; return f[len(f)-4] + " " + f[len(f)-3] } // CPUS MEMORY, before DISK and AGE
	if last2("c1") != "- -" || last2("c2") != "2 256MiB" || last2("v1") != "1 1GiB" || rows["c1"][1] != "container" {
		t.Errorf("list:\n%s", out)
	}
}

func TestLaunchContainerErrors(t *testing.T) {
	sock, _ := daemon(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"both kinds":      {[]string{"launch", "c1", "--container", "--microvm", "--image", "alpine:3"}, "exclusive"},
		"two names":       {[]string{"launch", "a", "b", "--container", "--image", "x"}, "accepts 1 arg"},
		"no image":        {[]string{"launch", "c1", "--container"}, "image is required"},
		"a VM setting":    {[]string{"launch", "c1", "--container", "--image", "alpine:3", "--kernel", "/k"}, "kernel is not for containers"},
		"agent":           {[]string{"launch", "c1", "--container", "--image", "alpine:3", "--agent"}, "agent is not for containers"},
		"command on a VM": {[]string{"launch", "v1", "--image", "debian-13", "--", "ls"}, "only for containers"},
		"env on a VM":     {[]string{"launch", "v1", "--image", "debian-13", "-e", "A=b"}, "only for containers"},
		"bad env":         {[]string{"launch", "c1", "--container", "--image", "alpine:3", "-e", "NOEQUALS"}, "KEY=value"},
	} {
		if r := cmd(t, sock, tc.args...); r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, r.err, tc.want)
		}
	}
}

func TestLogsCommand(t *testing.T) {
	sock, b := daemon(t)
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	must(t, sock, "launch", "v1", "--image", "debian-13")

	var o, e bytes.Buffer
	root := NewRoot(Options{Stdout: &o, Stderr: &e})
	root.SetArgs([]string{"--socket", sock, "logs", "--tail", "5", "c1"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o.String() != "log line from c1\n" || e.String() != "error line from c1\n" {
		t.Errorf("stdout %q stderr %q", o.String(), e.String())
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "Logs c1 follow=false tail=5" {
		t.Errorf("calls = %v", calls)
	}

	if r := cmd(t, sock, "logs", "v1"); r.err == nil || !strings.Contains(r.err.Error(), "bunk console") {
		t.Errorf("a VM: %v", r.err)
	}
	if r := cmd(t, sock, "logs", "nope"); r.err == nil || !strings.Contains(r.err.Error(), "nope") {
		t.Errorf("unknown: %v", r.err)
	}
}

func TestLogsFollowEndsWithTheContext(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	var mu sync.Mutex
	var buf bytes.Buffer
	o := &lockedWriter{&mu, &buf}
	root := NewRoot(Options{Stdout: o, Stderr: &bytes.Buffer{}})
	out := func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
	root.SetArgs([]string{"--socket", sock, "logs", "-f", "c1"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	waitFor(t, func() bool { return strings.Contains(out(), "log line from c1") })
	cancel() // Ctrl-C
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ending a follow is not an error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
}

// startDaemon runs `bunk daemon` in-process with a config that points at the given engine socket.
func startDaemon(t *testing.T, engineSocket string) (sock string) {
	t.Helper()
	sock = shortSock(t)
	cfg := writeConfig(t, "container_engines:\n  - unix://"+engineSocket+"\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		root := NewRoot(Options{Version: "test", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
		root.SetArgs([]string{"--config", cfg, "--socket", sock, "--storage", t.TempDir(), "daemon"})
		root.ExecuteContext(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	if err := client.New(sock).WaitReady(context.Background(), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	return sock
}

// The whole stack except a real engine: CLI, the daemon's API, the router, the container manager and
// the engine client, against the fake engine on a unix socket.
func TestRealDaemonRunsContainersOnTheEngine(t *testing.T) {
	e := enginetest.Start(t)
	sock := startDaemon(t, e.Socket)

	out := must(t, sock, "launch", "c1", "--container", "--image", "alpine:3", "-e", "GREETING=hi", "--cpus", "2", "--memory", "128MiB", "--", "sleep", "60")
	if out != "c1: created\nc1: started\n" {
		t.Fatalf("out = %q", out)
	}
	if c, ok := e.Get("bunk-c1"); !ok || c.Status != "running" || c.NanoCPUs != 2e9 || c.MemoryBytes != 128<<20 || strings.Join(c.Cmd, " ") != "sleep 60" {
		t.Fatalf("the engine has %+v", c)
	}
	if list := must(t, sock, "list"); !strings.Contains(list, "c1") || !strings.Contains(list, "container") || !strings.Contains(list, "running") {
		t.Errorf("list:\n%s", list)
	}
	if got := must(t, sock, "logs", "c1"); got != "hello from bunk-c1\n" {
		t.Errorf("logs = %q", got)
	}
	// exec goes through the engine's exec, not a guest agent.
	if got := must(t, sock, "exec", "-e", "WHO=me", "c1", "sh", "-c", "echo $WHO"); got != "me\n" {
		t.Errorf("exec = %q", got)
	}
	if r := cmd(t, sock, "exec", "c1", "sh", "-c", "exit 3"); exitCode(r.err) != 3 {
		t.Errorf("exec status: %v", r.err)
	}
	// --user is the engine's own User for the exec (the fake does not switch users, it records the request).
	if got := must(t, sock, "exec", "--user", "1000:1000", "c1", "true"); got != "" || e.LastExecUser() != "1000:1000" {
		t.Errorf("exec --user: out %q, the engine was asked for %q", got, e.LastExecUser())
	}
	if r := cmd(t, sock, "exec", "--user", "bad user", "c1", "true"); r.err == nil || !strings.Contains(r.err.Error(), "user") {
		t.Errorf("a malformed --user must be refused before connecting: %v", r.err)
	}

	must(t, sock, "stop", "c1")
	if r := cmd(t, sock, "exec", "c1", "true"); r.err == nil || !strings.Contains(r.err.Error(), "not running") {
		t.Errorf("exec in a stopped container: %v", r.err)
	}
	must(t, sock, "start", "c1")
	must(t, sock, "stop", "--force", "c1")
	must(t, sock, "delete", "c1")
	if _, ok := e.Get("bunk-c1"); ok {
		t.Error("the container survived delete")
	}
	if list := must(t, sock, "list"); strings.Contains(list, "c1") {
		t.Errorf("c1 is still listed:\n%s", list)
	}
}

func TestDaemonWithoutAnEngineSaysSo(t *testing.T) {
	sock := startDaemon(t, filepath.Join(t.TempDir(), "no-engine.sock"))
	r := cmd(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	if r.err == nil || !strings.Contains(r.err.Error(), "no container engine") || !strings.Contains(r.err.Error(), "no-engine.sock") {
		t.Fatalf("got %v", r.err)
	}
	if !strings.Contains(r.out, "c1: created") { // the record exists, and the next try can work
		t.Errorf("out = %q", r.out)
	}
	if l := must(t, sock, "list"); !strings.Contains(l, "unknown") {
		t.Errorf("a container whose engine is unreachable has an unknown state:\n%s", l)
	}
}

// Containers are documents like VMs in a manifest: the same apply, the same export.
func TestApplyAndExportAContainerManifest(t *testing.T) {
	e := enginetest.Start(t)
	sock := startDaemon(t, e.Socket)
	f := writeManifest(t, `name: web
kind: container
image: alpine:3
command: [sleep, "60"]
env: [A=b]
memory: 64MiB
`)
	if out := applied(t, sock, "-f", f); !strings.Contains(out, "web") {
		t.Fatalf("apply: %q", out)
	}
	if c, ok := e.Get("bunk-web"); !ok || c.Status != "running" || c.MemoryBytes != 64<<20 {
		t.Fatalf("the engine has %+v", c)
	}
	if out := applied(t, sock, "-f", f); out != "web: unchanged\n" {
		t.Errorf("a second apply of the same file changed something: %q", out)
	}
	// Changing the image shows as a change that needs a restart, like any running instance.
	g := writeManifest(t, strings.Replace(`name: web
kind: container
image: busybox
command: [sleep, "60"]
env: [A=b]
memory: 64MiB
`, "\t", "", -1))
	out := applied(t, sock, "-f", g)
	if !strings.Contains(out, "image") || !strings.Contains(out, "restart") {
		t.Errorf("apply of a changed image: %q", out)
	}
	exp := must(t, sock, "export", "web")
	for _, want := range []string{"kind: container", "image: busybox", "env:", "- A=b", "memory: 64MiB"} {
		if !strings.Contains(exp, want) {
			t.Errorf("export lacks %q:\n%s", want, exp)
		}
	}
}

func TestPublishedPortsReachTheEngineAndChangesRecreateTheContainer(t *testing.T) {
	e := enginetest.Start(t)
	sock := startDaemon(t, e.Socket)
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3", "-p", "8080:80", "-p", "0.0.0.0:5353:53/udp", "--", "sleep", "60")
	c, ok := e.Get("bunk-c1")
	if !ok {
		t.Fatal("no container")
	}
	// Loopback is the default host address: the engine would otherwise open the port to the network.
	if want := "0.0.0.0:5353->53/udp,127.0.0.1:8080->80/tcp"; strings.Join(c.Ports, ",") != want {
		t.Errorf("ports = %v, want %s", c.Ports, want)
	}
	if r := cmd(t, sock, "launch", "c2", "--container", "--image", "alpine:3", "-p", "nonsense"); r.err == nil || !strings.Contains(r.err.Error(), "port") {
		t.Errorf("a malformed port was accepted: %v", r.err)
	}

	// Changing the ports in a manifest recreates the container at its next start.
	f := writeManifest(t, "name: c1\nkind: container\nimage: alpine:3\ncommand: [sleep, '60']\nports: ['9090:80']\n")
	if out := applied(t, sock, "-f", f); !strings.Contains(out, "update ports (restart to apply)") {
		t.Errorf("apply: %q", out)
	}
	must(t, sock, "stop", "c1")
	must(t, sock, "start", "c1")
	if c, _ := e.Get("bunk-c1"); strings.Join(c.Ports, ",") != "127.0.0.1:9090->80/tcp" {
		t.Errorf("after the update: %v", c.Ports)
	}
}

func TestVolumesReachTheEngineAsBinds(t *testing.T) {
	e := enginetest.Start(t)
	sock := startDaemon(t, e.Socket)
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3", "-v", "/srv/data:/data:ro,Z", "-v", "pgdata:/var/lib/pg", "--", "sleep", "60")
	c, _ := e.Get("bunk-c1")
	if got, want := strings.Join(c.Binds, " "), "/srv/data:/data:ro,Z pgdata:/var/lib/pg"; got != want {
		t.Errorf("binds = %q, want %q", got, want)
	}
	if r := cmd(t, sock, "launch", "web9", "--image", "debian-13", "-v", "/srv:/data"); r.err == nil || !strings.Contains(r.err.Error(), "only for containers") {
		t.Errorf("a VM with a volume: %v", r.err)
	}
	f := writeManifest(t, "name: c1\nkind: container\nimage: alpine:3\ncommand: [sleep, '60']\nvolumes: ['/srv/other:/data']\n")
	if out := applied(t, sock, "-f", f); !strings.Contains(out, "update volumes (restart to apply)") {
		t.Errorf("apply: %q", out)
	}
	must(t, sock, "stop", "c1")
	must(t, sock, "start", "c1")
	if c, _ := e.Get("bunk-c1"); strings.Join(c.Binds, " ") != "/srv/other:/data" {
		t.Errorf("after the update: %v", c.Binds)
	}
}

// What the container printed is shown on a terminal without the sequences that set the title, write the clipboard or make
// the terminal answer; to a pipe it is passed through untouched, as a script would want.
func TestLogsOnATerminalDropControlSequencesAndInAPipeKeepsThem(t *testing.T) {
	sock, b := daemon(t)
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	b.LogsText = "ok \x1b[32mgreen\x1b[0m\x1b]0;owned\x07\x1b]52;c;aGk=\x07\x1b[6n done\n"

	if r := runOpts(t, Options{Terminal: true}, "--socket", sock, "logs", "c1"); r.err != nil || r.out != "ok \x1b[32mgreen\x1b[0m done\n" {
		t.Errorf("on a terminal: %q %v", r.out, r.err)
	}
	if r := runOpts(t, Options{}, "--socket", sock, "logs", "c1"); r.err != nil || r.out != b.LogsText {
		t.Errorf("in a pipe: %q %v", r.out, r.err)
	}
}
