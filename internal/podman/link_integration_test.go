//go:build integration && linux

package podman

import (
	"bytes"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/htcosta/bunk/internal/network"
)

// The private segment of the user-mode design stands on this: a helper running as root puts one end of a veth pair into the network
// namespace of a container that Podman runs (for a user, in the rootless case), the other on a bunk bridge. The container has no
// network of its own (netns none), so its namespace is /proc/PID/ns/net of the init process Podman reports.
//
// It needs root, and a Podman whose pids are this machine's (the service run with --pid=host), which is why it is a test of its own:
//
//	sudo env BUNK_PODMAN_SOCKET=unix:///... BUNK_ITEST_SHARED_PIDNS=1 go test -tags integration -run TestRealPodmanContainerLink ./internal/podman
func TestRealPodmanContainerLink(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("BUNK_ITEST_SHARED_PIDNS") == "" {
		t.Skip("needs root and a Podman that shares this machine's pids")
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
	// The pid is real here: its namespace is a file this process can open, as root, whatever user the container belongs to.
	if st, err := os.Stat(ct.NetworkSettings.SandboxKey); err != nil {
		t.Fatalf("the namespace %s cannot be reached: %v", ct.NetworkSettings.SandboxKey, err)
	} else if uid := st.Sys().(*syscall.Stat_t).Uid; uid != 0 {
		t.Logf("the namespace belongs to uid %d: a container of a user, not of root", uid)
	}

	// A namespace of its own for the bridge, so that nothing of the runner's is touched; the thread is not given back.
	runtime.LockOSThread()
	if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	h := network.SysHost{}
	gw := netip.MustParsePrefix("10.99.0.1/24")
	if _, err := h.EnsureBridge("bkitest0", gw); err != nil {
		t.Fatal(err)
	}
	link := network.ContainerLink{
		HostIf: "bkitestv0", Bridge: "bkitest0", PID: ct.State.Pid, IfName: "eth0", MAC: "02:00:00:00:99:01",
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
