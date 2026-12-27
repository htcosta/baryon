//go:build integration && linux

package netd

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/podman"
)

// The claim the user-mode design stands on, against a real Podman 6.2: the helper (root) puts a container on a baryon network for the user
// whose container it is, and for nobody else. In the rootless job the container is the Podman user's (uid 1000), in the rootful job it is
// root's, and the answers are the opposite for that user: a rootless container is its user's to link, a root's is nobody's but root's.
//
// It needs root, and a Podman in the pid namespace the test runs in (how podman.yml runs it, in the container that holds Podman):
//
//	sudo env BARYON_PODMAN_SOCKET=unix:///... BARYON_ITEST_SHARED_PIDNS=1 [BARYON_ITEST_ROOTLESS=1] ./netd.test -test.run TestRealPodmanContainer
func TestRealPodmanContainerIsLinkedForItsOwnerOnly(t *testing.T) {
	psock := os.Getenv("BARYON_PODMAN_SOCKET")
	if psock == "" || os.Getenv("BARYON_ITEST_SHARED_PIDNS") == "" {
		t.Skip("needs a Podman in this pid namespace (BARYON_PODMAN_SOCKET, BARYON_ITEST_SHARED_PIDNS)")
	}
	rootless := os.Getenv("BARYON_ITEST_ROOTLESS") != ""
	sock, _ := realHelper(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pc, err := podman.Connect(ctx, psock)
	if err != nil {
		t.Fatal(err)
	}
	const image = "quay.io/libpod/alpine:latest"
	if err := pc.Pull(ctx, image, nil); err != nil {
		t.Fatal(err)
	}
	id, err := pc.Create(ctx, podman.CreateOptions{Name: "baryon-itest-netd", Image: image, Cmd: []string{"sleep", "300"}, NetworkMode: "none",
		Labels: map[string]string{"baryon.managed": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Remove(context.Background(), id, true) })
	if err := pc.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	ct, err := pc.Inspect(ctx, id)
	if err != nil || ct.State.Pid <= 0 {
		t.Fatalf("%+v %v", ct.State, err)
	}
	pid := strconv.Itoa(ct.State.Pid)
	owner := initOwner(t, ct.State.Pid)
	t.Logf("the container's init process %s belongs to uid %d (rootless job: %v)", pid, owner, rootless)
	if rootless == (owner == 0) {
		t.Fatalf("this is meant to be a container of uid %d's, but its init process is uid %d's", map[bool]int{true: ptPodmanUser, false: 0}[rootless], owner)
	}

	link := func(uid uint32, name string) []string {
		c := startCaller(t, sock, uid, "link-pid", "BARYON_NAME="+name, "BARYON_PID="+pid)
		return c.finish()
	}

	// the user whose container it is, if it is anybody's of the users the policy has
	out := link(ptPodmanUser, "pc1")
	if rootless {
		if has(out, "OK link") == "" {
			t.Fatalf("a rootless container refused to its own user: %q", out)
		}
		// what the container itself sees
		ex, err := pc.StartExec(ctx, id, podman.ExecOptions{Cmd: []string{"ip", "-o", "addr", "show", "eth0"}})
		if err != nil {
			t.Fatal(err)
		}
		var o, e bytes.Buffer
		ex.CloseStdin()
		ex.Copy(&o, &e)
		ex.Close()
		if !strings.Contains(o.String(), "10.77.0.6/24") {
			t.Errorf("eth0 of the container: %q %q", o.String(), e.String())
		}
	} else if l := has(out, "ERR link"); !strings.Contains(l, "denied") || !strings.Contains(l, "not in a container of yours") {
		t.Fatalf("a container of root's, for a user: %q", out)
	}

	// anybody else: refused, for a rootless container and for a root's
	if l := has(link(ptUser1, "pc2"), "ERR link"); !strings.Contains(l, "denied") || !strings.Contains(l, "not in a container of yours") {
		t.Errorf("another user: %q", l)
	}
}
