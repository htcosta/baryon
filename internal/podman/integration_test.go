//go:build integration

package podman

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests talk to a real Podman (6.2 or later), not the fake: the wire shapes of docs/podman-api.md come from reading Podman's
// source, and this is where they meet Podman itself. They need a socket:
//
//	BUNK_PODMAN_SOCKET=unix:///run/user/1000/podman/podman.sock go test -tags integration -run TestRealPodman ./internal/podman
//
// The .github/workflows/podman.yml job runs them against the official Podman image, rootful and rootless. Everything they make is
// named bunk-itest-* and removed at the end.

const testImage = "quay.io/libpod/alpine:latest"

func realClient(t *testing.T) *Client {
	t.Helper()
	sock := os.Getenv("BUNK_PODMAN_SOCKET")
	if sock == "" {
		t.Skip("BUNK_PODMAN_SOCKET is not set: no real Podman to talk to")
	}
	c, err := Connect(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	ver, _ := c.Version(context.Background())
	t.Logf("Podman %s at %s", ver.Version, sock)
	return c
}

func realCtx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return c
}

// makeContainer creates a container named bunk-itest-NAME and removes it when the test ends.
func makeContainer(t *testing.T, c *Client, name string, o CreateOptions) string {
	t.Helper()
	o.Name, o.Image = "bunk-itest-"+name, testImage
	if o.Labels == nil {
		o.Labels = map[string]string{}
	}
	o.Labels["bunk.managed"] = "true"
	o.Labels["bunk.instance"] = name
	id, err := c.Create(realCtx(t), o)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() { c.Remove(context.Background(), id, true) })
	return id
}

func TestRealPodmanPullInspectLimitsAndRemove(t *testing.T) {
	c := realClient(t)
	var progress bytes.Buffer
	if err := c.Pull(realCtx(t), testImage, &progress); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if has, err := c.HasImage(realCtx(t), testImage); err != nil || !has {
		t.Fatalf("HasImage after pulling: %v %v", has, err)
	}
	if has, err := c.HasImage(realCtx(t), "quay.io/libpod/no-such-image-bunk:1"); err != nil || has {
		t.Fatalf("HasImage of nothing: %v %v", has, err)
	}
	if err := c.Pull(realCtx(t), "quay.io/libpod/no-such-image-bunk:1", nil); err == nil {
		t.Error("pulling an image that does not exist worked")
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { // a Podman that is another user (rootless, in a container) must be able to read it
		t.Fatal(err)
	}
	id := makeContainer(t, c, "limits", CreateOptions{
		Cmd: []string{"sleep", "300"}, Env: []string{"A=b", "C=d=e"}, NetworkMode: "none",
		MemoryBytes: 128 << 20, NanoCPUs: 500_000_000,
		Binds: []string{dir + ":/mnt/host:ro", "bunk-itest-vol:/mnt/vol"},
	})
	ct, err := c.Inspect(realCtx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	if ct.Name != "bunk-itest-limits" || ct.State.Running || ct.Config.Labels["bunk.instance"] != "limits" {
		t.Errorf("inspect: %+v", ct)
	}
	if ct.HostConfig.Memory != 128<<20 || ct.HostConfig.NanoCpus != 500_000_000 {
		t.Errorf("limits as created: memory %d, nano cpus %d", ct.HostConfig.Memory, ct.HostConfig.NanoCpus)
	}
	var sawBind, sawVolume bool
	for _, m := range ct.Mounts {
		sawBind = sawBind || (m.Type == "bind" && m.Destination == "/mnt/host" && !m.RW)
		sawVolume = sawVolume || (m.Type == "volume" && m.Destination == "/mnt/vol")
	}
	if !sawBind || !sawVolume {
		t.Errorf("mounts: %+v", ct.Mounts)
	}

	// the limits change on a stopped container, and on a running one
	if err := c.UpdateLimits(realCtx(t), id, 256<<20, 1_000_000_000); err != nil {
		t.Fatalf("update (stopped): %v", err)
	}
	if ct, _ = c.Inspect(realCtx(t), id); ct.HostConfig.Memory != 256<<20 || ct.HostConfig.NanoCpus != 1_000_000_000 {
		t.Errorf("after the update: memory %d, nano cpus %d", ct.HostConfig.Memory, ct.HostConfig.NanoCpus)
	}
	if err := c.Start(realCtx(t), id); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(realCtx(t), id); err != nil { // already running: not an error
		t.Errorf("a second start: %v", err)
	}
	memory, nanoCPUs := int64(256<<20), int64(1_000_000_000) // what the update of the stopped container set
	if os.Getenv("BUNK_ITEST_NO_CGROUPS") != "" {
		t.Log("no cgroups for this Podman (a rootless user in a container): the live update is not tried")
	} else {
		if err := c.UpdateLimits(realCtx(t), id, 192<<20, 750_000_000); err != nil {
			t.Fatalf("update (running): %v", err)
		}
		memory, nanoCPUs = 192<<20, 750_000_000
	}
	ct, _ = c.Inspect(realCtx(t), id)
	if !ct.State.Running || ct.State.Pid <= 0 || ct.HostConfig.Memory != memory || ct.HostConfig.NanoCpus != nanoCPUs {
		t.Errorf("running: %+v memory %d nano cpus %d", ct.State, ct.HostConfig.Memory, ct.HostConfig.NanoCpus)
	}
	if want := fmt.Sprintf("/proc/%d/ns/net", ct.State.Pid); ct.NetworkSettings.SandboxKey != want {
		t.Errorf("the network namespace of a container with none of its own is %q, want %q", ct.NetworkSettings.SandboxKey, want)
	}
	if os.Getenv("BUNK_ITEST_SHARED_PIDNS") != "" { // the pid is only this machine's when Podman runs in it, not in a container of its own
		if _, err := os.Stat(ct.NetworkSettings.SandboxKey); err != nil {
			t.Errorf("the namespace cannot be reached from here: %v", err)
		}
	}
	if os.Getenv("BUNK_ITEST_NO_CGROUPS") == "" { // the stats are the cgroup's
		if u, err := c.Usage(realCtx(t), id); err != nil || u.MemLimit == 0 {
			t.Errorf("usage: %+v %v", u, err)
		}
	}

	l, err := c.List(realCtx(t), "bunk.instance=limits")
	if err != nil || len(l) != 1 || l[0].Names[0] != "bunk-itest-limits" || l[0].State != "running" {
		t.Errorf("list: %+v %v", l, err)
	}

	if err := c.Stop(realCtx(t), id, 1*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(realCtx(t), id, 1*time.Second); err != nil { // already stopped: not an error
		t.Errorf("a second stop: %v", err)
	}
	if err := c.Remove(realCtx(t), id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inspect(realCtx(t), id); !errors.Is(err, ErrNotFound) {
		t.Errorf("a removed container: %v", err)
	}
	if _, err := c.Create(realCtx(t), CreateOptions{Name: "bunk-itest-dup", Image: testImage}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Remove(context.Background(), "bunk-itest-dup", true) })
	if _, err := c.Create(realCtx(t), CreateOptions{Name: "bunk-itest-dup", Image: testImage}); !errors.Is(err, ErrConflict) {
		t.Errorf("a name already in use: %v", err)
	}
}

func TestRealPodmanLogsAndEvents(t *testing.T) {
	c := realClient(t)
	if err := c.Pull(realCtx(t), testImage, nil); err != nil {
		t.Fatal(err)
	}
	evCtx, stop := context.WithCancel(realCtx(t))
	defer stop()
	events, err := c.Events(evCtx, "bunk.instance=events")
	if err != nil {
		t.Fatal(err)
	}
	id := makeContainer(t, c, "events", CreateOptions{
		Cmd: []string{"sh", "-c", "echo to-stdout; echo to-stderr >&2; sleep 1; exit 3"}, NetworkMode: "none",
		Labels: map[string]string{"bunk.instance": "events"},
	})
	if err := c.Start(realCtx(t), id); err != nil {
		t.Fatal(err)
	}
	var seen []string
	exit := ""
	deadline := time.After(60 * time.Second)
	for exit == "" {
		select {
		case ev := <-events:
			seen = append(seen, ev.Action)
			if ev.ID != id {
				t.Errorf("an event for another container: %+v", ev)
			}
			if ev.Action == "died" {
				exit = ev.Attributes["containerExitCode"]
			}
		case <-deadline:
			t.Fatalf("no died event; saw %v", seen)
		}
	}
	if exit != "3" {
		t.Errorf("the exit code of the died event is %q, want 3 (events %v)", exit, seen)
	}
	var out, errOut bytes.Buffer
	if err := c.Logs(realCtx(t), id, LogsOptions{Tail: -1}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "to-stdout") || !strings.Contains(errOut.String(), "to-stderr") || strings.Contains(out.String(), "to-stderr") {
		t.Errorf("logs: stdout %q stderr %q", out.String(), errOut.String())
	}
	if ct, _ := c.Inspect(realCtx(t), id); ct.State.Running || ct.State.ExitCode != 3 {
		t.Errorf("after it exited: %+v", ct.State)
	}
}

func TestRealPodmanExecAndItsSignal(t *testing.T) {
	c := realClient(t)
	if err := c.Pull(realCtx(t), testImage, nil); err != nil {
		t.Fatal(err)
	}
	id := makeContainer(t, c, "exec", CreateOptions{Cmd: []string{"sleep", "300"}, NetworkMode: "none"})
	if err := c.Start(realCtx(t), id); err != nil {
		t.Fatal(err)
	}

	run := func(cmd ...string) (stdout, stderr string, code int, ex *Exec) {
		t.Helper()
		ex, err := c.StartExec(realCtx(t), id, ExecOptions{Cmd: cmd})
		if err != nil {
			t.Fatal(err)
		}
		var o, e bytes.Buffer
		ex.CloseStdin()
		if err := ex.Copy(&o, &e); err != nil {
			t.Fatal(err)
		}
		code, err = ex.ExitCode(realCtx(t))
		if err != nil {
			t.Fatal(err)
		}
		ex.Close()
		return o.String(), e.String(), code, ex
	}
	out, errOut, code, _ := run("sh", "-c", "echo out; echo err >&2; exit 3")
	if out != "out\n" || errOut != "err\n" || code != 3 {
		t.Errorf("exec: %q %q %d", out, errOut, code)
	}

	ex, err := c.StartExec(realCtx(t), id, ExecOptions{Cmd: []string{"sleep", "120"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	time.Sleep(time.Second)
	if err := ex.Signal(realCtx(t), syscall.SIGTERM); err != nil {
		t.Fatalf("exec kill: %v", err)
	}
	ctx, cancel := context.WithTimeout(realCtx(t), 30*time.Second)
	defer cancel()
	code, err = ex.ExitCode(ctx)
	if err != nil || code != 128+15 {
		t.Errorf("the signalled command ended with %d (%v), want %d", code, err, 128+15)
	}
	if err := ex.Signal(realCtx(t), syscall.SIGTERM); err != nil { // already gone: not an error
		t.Errorf("signalling a command that ended: %v", err)
	}
}
