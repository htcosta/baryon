//go:build integration && linux

package podman

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/htcosta/baryon/internal/network"
)

// initOwner is the real uid of a process, as the host sees it.
func initOwner(t *testing.T, pid int) int {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "Uid:" {
			n, err := strconv.Atoi(f[1])
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatalf("no Uid in /proc/%d/status", pid)
	return -1
}

// The private segment of the user-mode design stands on this: a helper running as root puts one end of a veth pair into the network
// namespace of a container that Podman runs (for a user, in the rootless case), the other on a baryon bridge. The container has no
// network of its own (netns none), so its namespace is /proc/PID/ns/net of the init process Podman reports.
//
// It needs root, and a Podman in the pid namespace the test runs in (BARYON_ITEST_SHARED_PIDNS), which is why it is a test of its own:
//
//	sudo env BARYON_PODMAN_SOCKET=unix:///... BARYON_ITEST_SHARED_PIDNS=1 go test -tags integration -run TestRealPodmanContainerLink ./internal/podman
//
// In CI it is run by docker exec, as root, in the container that holds Podman (.github/workflows/podman.yml).
func TestRealPodmanContainerLink(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("BARYON_ITEST_SHARED_PIDNS") == "" {
		t.Skip("needs root and a Podman in this pid namespace")
	}
	c := realClient(t)
	if err := c.Pull(realCtx(t), testImage, nil); err != nil {
		t.Fatal(err)
	}
	id := makeContainer(t, c, "link", CreateOptions{Cmd: []string{"sleep", "300"}, NetworkMode: "none"})
	if err := c.Start(realCtx(t), id); err != nil {
		t.Fatal(err)
	}
	ct, err := c.Inspect(realCtx(t), id)
	if err != nil || ct.State.Pid <= 0 {
		t.Fatalf("inspect: %+v %v", ct.State, err)
	}
	// The pid is real here: its namespace is a file this process can open, as root, whatever user the container belongs to. Whose
	// container it is shows in the owner of its init process (a rootless one is a user's, or a sub-uid of it, never root).
	if _, err := os.Stat(ct.NetworkSettings.SandboxKey); err != nil {
		t.Fatalf("the namespace %s cannot be reached: %v", ct.NetworkSettings.SandboxKey, err)
	}
	owner := initOwner(t, ct.State.Pid)
	t.Logf("the init process %d of the container belongs to uid %d", ct.State.Pid, owner)
	if os.Getenv("BARYON_ITEST_ROOTLESS") != "" && owner == 0 {
		t.Fatal("this is meant to be a rootless container, and its init process is root's")
	}

	// A namespace of its own for the bridge, so that nothing of the runner's is touched; the thread is not given back.
	runtime.LockOSThread()
	if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	h := network.SysHost{}
	gw := netip.MustParsePrefix("10.99.0.1/24")
	if _, err := h.EnsureBridge("bnitest0", gw); err != nil {
		t.Fatal(err)
	}
	link := network.ContainerLink{
		HostIf: "bnitestv0", Bridge: "bnitest0", PID: ct.State.Pid, IfName: "eth0", MAC: "02:00:00:00:99:01",
		Addr: netip.MustParsePrefix("10.99.0.2/24"), Gateway: gw.Addr(),
	}
	if err := h.EnsureContainerLink(link); err != nil {
		t.Fatalf("EnsureContainerLink into the container of Podman: %v", err)
	}
	if err := h.EnsureContainerLink(link); err != nil { // after a daemon restart: only a reconnect
		t.Errorf("a second EnsureContainerLink: %v", err)
	}

	// What the container itself sees.
	out := func(cmd ...string) string {
		t.Helper()
		ex, err := c.StartExec(realCtx(t), id, ExecOptions{Cmd: cmd})
		if err != nil {
			t.Fatal(err)
		}
		defer ex.Close()
		var o, e bytes.Buffer
		ex.CloseStdin()
		ex.Copy(&o, &e)
		if code, err := ex.ExitCode(realCtx(t)); err != nil || code != 0 {
			t.Fatalf("%v: exit %d %v: %s", cmd, code, err, e.String())
		}
		return o.String()
	}
	if got := out("ip", "-o", "addr", "show", "eth0"); !strings.Contains(got, "10.99.0.2/24") {
		t.Errorf("eth0 of the container: %q", got)
	}
	if got := out("ip", "link", "show", "eth0"); !strings.Contains(got, "02:00:00:00:99:01") {
		t.Errorf("the MAC of eth0: %q", got)
	}
	if got := out("ip", "route"); !strings.Contains(got, "default via 10.99.0.1") {
		t.Errorf("the routes of the container: %q", got)
	}
}
