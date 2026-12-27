//go:build e2e

package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testContainer(t *testing.T) {
	cleanup(t, "web", "stubborn", "polite")
	data := scratch(t)
	write(t, filepath.Join(data, "index.html"), "served from a volume\n")

	out := bn(t, "launch", "web", "--container", "--image", busybox, "--network", "default",
		"--env", "GREETING=hello", "-e", "OTHER=two words", "--volume", data+":/data:ro,z", "--publish", "8081:80",
		"--", "sh", "-c", `echo "started $GREETING"; exec httpd -f -p 80 -h /data`)
	contains(t, "launch", out, "created", "started")
	bn(t, "wait", "web", "--timeout", "1m")

	if got := httpGet(t, "http://127.0.0.1:8081/index.html"); got != "served from a volume\n" {
		t.Errorf("the published port serves %q", got)
	}
	i := info(t, "web")
	if !strings.HasPrefix(i.IP, "10.87.0.") {
		t.Errorf("the container has no address on the shared network: %q", i.IP)
	}
	contains(t, "list", bn(t, "list"), "web", "container", "running")
	if got := bn(t, "exec", "web", "sh", "-c", `echo "$GREETING/$OTHER"; cat /data/index.html`); got != "hello/two words\nserved from a volume\n" {
		t.Errorf("env and volume: %q", got)
	}
	if got := bn(t, "exec", "-w", "/data", "-u", "nobody", "-e", "A=1", "web", "sh", "-c", `pwd; id -un; echo $A`); got != "/data\nnobody\n1\n" {
		t.Errorf("exec -w -u -e: %q", got)
	}
	contains(t, "exec -t", bn(t, "exec", "-t", "web", "tty"), "/dev/pts/")
	if r := bnRun(t, time.Minute, "", "exec", "web", "sh", "-c", "exit 7"); r.code != 7 {
		t.Errorf("exit status from a container: %s", r)
	}
	if r := bnRun(t, time.Minute, "in\n", "exec", "-T", "web", "cat"); r.stdout != "in\n" {
		t.Errorf("input to a container: %s", r)
	}
	if r := bnRun(t, time.Minute, "", "exec", "web", "touch", "/data/x"); r.code == 0 {
		t.Error("a :ro volume is writable")
	}
	contains(t, "logs", bn(t, "logs", "web"), "started hello")
	follow, stopFollow := background(t, "logs", "--follow", "web")
	eventually(t, time.Minute, "logs --follow", func() error {
		if !strings.Contains(follow(), "started hello") {
			return errText("nothing yet")
		}
		return nil
	})
	stopFollow()
	if got := bn(t, "logs", "--tail", "1", "web"); strings.Count(got, "\n") != 1 {
		t.Errorf("logs --tail 1: %q", got)
	}
	bnFail(t, "has no ssh", "ssh", "web")
	bnFail(t, "no snapshots", "snapshot", "create", "web", "s1")

	contains(t, "set", bn(t, "set", "web", "--cpus", "1", "--memory", "256MiB"), "in effect now")
	if got := bn(t, "exec", "web", "cat", "/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/cpu.max"); got != "268435456\n100000 100000\n" {
		t.Errorf("limits in the container: %q", got)
	}
	contains(t, "top", bn(t, "top", "--once"), "web")

	// PID 1 that ignores SIGTERM is killed after daemon.stop_timeout; one that handles it is not.
	bn(t, "launch", "stubborn", "--container", "--image", busybox, "--", "sleep", "3600")
	bn(t, "launch", "polite", "--container", "--image", busybox, "--", "sh", "-c", `trap "exit 0" TERM; while :; do sleep 1; done`)
	start := time.Now()
	contains(t, "stop of a PID 1 that ignores SIGTERM", bn(t, "stop", "stubborn"), "killed")
	if took := time.Since(start); took < stopTimeout || took > stopTimeout+40*time.Second {
		t.Errorf("stop_timeout is %s, the stop took %s", stopTimeout, took)
	}
	if got := bn(t, "stop", "polite"); strings.Contains(got, "killed") {
		t.Errorf("a container that handles SIGTERM was killed: %s", got)
	}

	bn(t, "stop", "web")
	bn(t, "start", "web")
	httpGet(t, "http://127.0.0.1:8081/index.html")
	bn(t, "stop", "--force", "web")
	contains(t, "rm", bn(t, "rm", "-y", "web", "stubborn", "polite"), "web: deleted")
}
