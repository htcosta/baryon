//go:build privileged && linux

package netd

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/htcosta/bunk/internal/network"
)

// These tests run the real helper (netlink, nftables, sockets, namespaces) as root, with callers that are other users: each caller is
// this test binary run again as that user, so that what the helper is told about who is calling is what the kernel says. They need
// root, /dev/net/tun, and the right to make a user namespace (on Ubuntu 24.04: kernel.apparmor_restrict_unprivileged_userns=0):
//
//	go test -c -tags privileged -o /tmp/netd.test ./internal/netd && sudo /tmp/netd.test -test.v
//
// They use the host's own network namespace, under names of their own (bkptest0), and clean up after themselves.

const (
	ptBridge = "bkptest0"
	ptNet    = "ptest"
	ptUser1  = 65534
	ptUser2  = 65533
)

func TestMain(m *testing.M) {
	if sc := os.Getenv("BUNK_NETD_CALLER"); sc != "" {
		os.Exit(callerMain(sc))
	}
	os.Exit(m.Run())
}

// ---- the caller: this binary, run as another user

// openTap attaches to a tap the way QEMU does (TUNSETIFF on /dev/net/tun), with no privilege: it works because the tap is the user's.
func openTap(name string) error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	req, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	req.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	return unix.IoctlIfreq(fd, unix.TUNSETIFF, req)
}

func say(format string, a ...any) { fmt.Printf(format+"\n", a...) }

func callerMain(scenario string) int {
	if scenario == "sleeper" { // a container of this user's, with no use of the helper: its pid is what others ask about
		sleeper := exec.Command("/bin/sleep", "300")
		sleeper.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET}
		if err := sleeper.Start(); err != nil {
			say("ERR sleeper %v", err)
			return 1
		}
		defer sleeper.Process.Kill()
		say("pid %d", sleeper.Process.Pid)
		say("READY")
		io.Copy(io.Discard, os.Stdin)
		return 0
	}
	c, err := Dial(os.Getenv("BUNK_NETD_SOCK"))
	if err != nil {
		say("ERR dial %v", err)
		return 1
	}
	defer c.Close()
	host := c.Host()
	logical := network.TapName(ptNet, os.Getenv("BUNK_NAME"))
	report := func(what string, err error) {
		switch {
		case err == nil:
			say("OK %s", what)
		default:
			code := "other"
			if e, ok := err.(*Error); ok {
				code = e.Code
			}
			say("ERR %s %s: %v", what, code, err)
		}
	}
	waitForEOF := func() { io.Copy(io.Discard, os.Stdin) }

	switch scenario {
	case "open":
		o, err := c.Open(ptNet)
		report("open", err)
		if err == nil {
			say("dhcp %s dns-udp %s dns-tcp %s", o.DHCP.LocalAddr(), o.DNSUDP.LocalAddr(), o.DNSTCP.Addr())
		}
		waitForEOF() // the network is held while the connection is
	case "hold":
		_, err := c.Open(ptNet)
		report("open", err)
		report("tap", host.EnsureTap(logical, ptBridge))
		say("tap %s", host.ActualTap(logical))
		report("qemu opens it", openTap(host.ActualTap(logical)))
		say("READY")
		waitForEOF()
		report("untap", host.DeleteTap(logical))
	case "tap-bad":
		_, err := c.Open(ptNet)
		report("open", err)
		_, _, err = c.call(Request{Op: OpTap, Network: ptNet, Name: "eth0"})
		report("tap eth0", err)
	case "link-own":
		// a container of this user's: a user and network namespace made by this process
		sleeper := exec.Command("/bin/sleep", "300")
		sleeper.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET}
		if err := sleeper.Start(); err != nil {
			say("ERR sleeper %v", err)
			return 1
		}
		defer sleeper.Process.Kill()
		_, err := c.Open(ptNet)
		report("open", err)
		l := network.ContainerLink{HostIf: logical, Bridge: ptBridge, PID: sleeper.Process.Pid, IfName: "eth0", MAC: "02:00:00:00:77:01",
			Addr: mustPrefix("10.77.0.5/24"), Gateway: mustAddr("10.77.0.1")}
		say("pid %d", sleeper.Process.Pid)
		report("link", host.EnsureContainerLink(l))
		report("link again", host.EnsureContainerLink(l))
		say("READY")
		waitForEOF()
	case "link-pid":
		pid, _ := strconv.Atoi(os.Getenv("BUNK_PID"))
		_, err := c.Open(ptNet)
		report("open", err)
		report("link", host.EnsureContainerLink(network.ContainerLink{HostIf: logical, Bridge: ptBridge, PID: pid, IfName: "eth0",
			MAC: "02:00:00:00:77:02", Addr: mustPrefix("10.77.0.6/24"), Gateway: mustAddr("10.77.0.1")}))
	default:
		say("ERR unknown scenario %s", scenario)
		return 2
	}
	return 0
}

// ---- the helper, and the means to run callers

func realHelper(t *testing.T) (sock string, srv *Server) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		t.Skip("needs /dev/net/tun")
	}
	dir, err := os.MkdirTemp("", "bknd")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o755)
	t.Cleanup(func() { os.RemoveAll(dir) })
	policy := filepath.Join(dir, "networks.yaml")
	text := fmt.Sprintf("networks:\n  %s:\n    mode: nat\n    bridge: %s\n    subnet: 10.77.0.0/24\n    users: [\"%d\", \"%d\"]\nlimits: {taps_per_user: 2, links_per_user: 3}\nfirewall: off\n", ptNet, ptBridge, ptUser1, ptUser2)
	if err := os.WriteFile(policy, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	srv = &Server{Policy: p, Sys: SysSystem{}, Logf: t.Logf}
	cleanup := func() {
		SysSystem{}.SetNAT(nil)
		if l, err := netlink.LinkByName(ptBridge); err == nil {
			netlink.LinkDel(l)
		}
		links, _ := netlink.LinkList()
		for _, l := range links {
			if n := l.Attrs().Name; strings.HasPrefix(n, "bk") && n != ptBridge && n != "bunk0" || strings.HasPrefix(n, "bv") {
				netlink.LinkDel(l)
			}
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	srv.Setup()
	if why := srv.down[ptNet]; why != "" {
		t.Fatalf("the network is not up: %s", why)
	}
	sock = filepath.Join(dir, "netd.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ctx, cancel := contextWithCancel()
	go func() { srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return sock, srv
}

type caller struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string
}

func startCaller(t *testing.T, sock string, uid uint32, scenario string, env ...string) *caller {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Dir = "/"
	cmd.Env = append([]string{"BUNK_NETD_CALLER=" + scenario, "BUNK_NETD_SOCK=" + sock, "PATH=/usr/bin:/bin"}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid, NoSetGroups: false, Groups: []uint32{}}}
	stdin, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	var errb strings.Builder
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the caller as %d: %v (is the test binary readable by that user?)", uid, err)
	}
	c := &caller{t: t, cmd: cmd, stdin: stdin, lines: make(chan string, 64)}
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			c.lines <- sc.Text()
		}
		close(c.lines)
	}()
	t.Cleanup(func() { stdin.Close(); cmd.Process.Kill(); cmd.Wait() })
	return c
}

// until waits for a line that starts with prefix, and returns every line up to it.
func (c *caller) until(prefix string) (all []string) {
	c.t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-c.lines:
			if !ok {
				c.t.Fatalf("the caller ended before %q; it said %q", prefix, all)
			}
			all = append(all, l)
			if strings.HasPrefix(l, prefix) {
				return all
			}
		case <-timeout:
			c.t.Fatalf("no %q from the caller; it said %q", prefix, all)
		}
	}
}

// finish closes the caller's input, and returns what else it said.
func (c *caller) finish() []string {
	c.stdin.Close()
	var all []string
	for l := range c.lines {
		all = append(all, l)
	}
	c.cmd.Wait()
	return all
}

func has(lines []string, prefix string) string {
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func sysfs(dev, file string) string {
	b, _ := os.ReadFile(filepath.Join("/sys/class/net", dev, file))
	return strings.TrimSpace(string(b))
}

// ---- the tests

func TestHelperOpensANetworkForAUserAndHandsOverItsSockets(t *testing.T) {
	sock, _ := realHelper(t)
	if l, err := netlink.LinkByName(ptBridge); err != nil {
		t.Fatalf("the bridge: %v", err)
	} else if addrs, _ := netlink.AddrList(l, netlink.FAMILY_V4); len(addrs) != 1 || addrs[0].IPNet.String() != "10.77.0.1/24" || l.Attrs().OperState == netlink.OperDown && l.Attrs().Flags&net.FlagUp == 0 {
		t.Errorf("the bridge has %v", addrs)
	}
	c := startCaller(t, sock, ptUser1, "open")
	out := c.until("dhcp")
	if has(out, "OK open") == "" {
		t.Fatalf("%q", out)
	}
	if l := has(out, "dhcp"); !strings.Contains(l, "dhcp 0.0.0.0:67 ") || !strings.Contains(l, "dns-udp 10.77.0.1:53 ") || !strings.HasSuffix(l, "dns-tcp 10.77.0.1:53") {
		t.Errorf("the sockets the caller was given: %s", l)
	}
	// while the first user holds it, the second is refused; the sockets are the first user's, so the port is taken as well
	c2 := startCaller(t, sock, ptUser2, "open")
	if out := c2.until("ERR"); !strings.Contains(out[len(out)-1], "busy") {
		t.Errorf("a second user: %q", out)
	}
	// and when the first one is gone, it is free
	c.finish()
	time.Sleep(200 * time.Millisecond)
	c3 := startCaller(t, sock, ptUser2, "open")
	if out := c3.until("dhcp"); has(out, "OK open") == "" {
		t.Errorf("after the first user left: %q", out)
	}
}

func TestHelperMakesTapsOwnedByTheCallerAndLimitsThem(t *testing.T) {
	sock, _ := realHelper(t)
	a := startCaller(t, sock, ptUser1, "hold", "BUNK_NAME=web1")
	out := a.until("READY")
	for _, l := range out {
		if strings.HasPrefix(l, "ERR") {
			t.Fatalf("%q", out)
		}
	}
	tap := strings.TrimPrefix(has(out, "tap "), "tap ")
	if tap != ActualTap(ptUser1, network.TapName(ptNet, "web1")) {
		t.Fatalf("the tap is %q", tap)
	}
	if got := sysfs(tap, "owner"); got != strconv.Itoa(ptUser1) {
		t.Errorf("the owner of %s is %q, want %d", tap, got, ptUser1)
	}
	if got, _ := os.Readlink(filepath.Join("/sys/class/net", tap, "master")); filepath.Base(got) != ptBridge {
		t.Errorf("%s is on %q, want %s", tap, got, ptBridge)
	}
	if got := sysfs(tap, "operstate"); got == "" {
		t.Error("no such device")
	}

	if l := has(out, "ERR qemu"); l != "" || has(out, "OK qemu opens it") == "" {
		t.Errorf("the user (as QEMU is) could not open the tap: %q", out)
	}
	if out := a.finish(); has(out, "OK untap") == "" {
		t.Errorf("%q", out)
	}
	if _, err := os.Stat("/sys/class/net/" + tap); err == nil {
		t.Error("the tap is still there after the user removed it")
	}

	// the name is the helper's to choose
	b := startCaller(t, sock, ptUser2, "tap-bad")
	if out := b.until("ERR tap"); !strings.Contains(out[len(out)-1], "invalid") {
		t.Errorf("a name of the caller's own: %q", out)
	}
}

func TestHelperLinksAContainerOfTheCallerAndOnlyThat(t *testing.T) {
	sock, _ := realHelper(t)

	// A container of the caller's: a user namespace they made, and a network namespace in it.
	a := startCaller(t, sock, ptUser1, "link-own", "BUNK_NAME=c1")
	out := a.until("READY")
	if l := has(out, "ERR"); l != "" {
		t.Fatalf("%q (a user namespace needs kernel.apparmor_restrict_unprivileged_userns=0 on Ubuntu 24.04)", out)
	}
	pid, _ := strconv.Atoi(strings.TrimPrefix(has(out, "pid "), "pid "))
	ns, err := netns.GetFromPath(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	eth, err := h.LinkByName("eth0")
	if err != nil {
		t.Fatalf("no eth0 in the container: %v", err)
	}
	addrs, _ := h.AddrList(eth, netlink.FAMILY_V4)
	routes, _ := h.RouteList(eth, netlink.FAMILY_V4)
	if len(addrs) != 1 || addrs[0].IPNet.String() != "10.77.0.5/24" || eth.Attrs().HardwareAddr.String() != "02:00:00:00:77:01" {
		t.Errorf("eth0: %v %v", addrs, eth.Attrs().HardwareAddr)
	}
	var def bool
	for _, r := range routes {
		def = def || ((r.Dst == nil || r.Dst.String() == "0.0.0.0/0") && r.Gw.String() == "10.77.0.1")
	}
	if !def {
		t.Errorf("the default route: %v", routes)
	}
	hostEnd := ActualLink(ptUser1, network.TapName(ptNet, "c1"))
	if got, _ := os.Readlink(filepath.Join("/sys/class/net", hostEnd, "master")); filepath.Base(got) != ptBridge {
		t.Errorf("the host end %s is on %q", hostEnd, got)
	}
	a.finish()

	// root's: a network namespace that belongs to the initial user namespace
	rootNs := exec.Command("/bin/sleep", "300")
	rootNs.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET}
	if err := rootNs.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rootNs.Process.Kill(); rootNs.Wait() })
	// another user's: a user and network namespace that ptUser2 made
	other := startCaller(t, sock, ptUser2, "sleeper")
	otherPid, _ := strconv.Atoi(strings.TrimPrefix(has(other.until("READY"), "pid "), "pid "))
	for what, p := range map[string]int{"root's": rootNs.Process.Pid, "another user's": otherPid} {
		c := startCaller(t, sock, ptUser1, "link-pid", "BUNK_NAME=x1", fmt.Sprintf("BUNK_PID=%d", p))
		out := c.until("ERR link")
		if !strings.Contains(out[len(out)-1], "denied") || !strings.Contains(out[len(out)-1], "not in a container of yours") {
			t.Errorf("a container that is %s: %q", what, out)
		}
		c.finish()
	}
	if _, err := net.InterfaceByName(ActualLink(ptUser1, network.TapName(ptNet, "x1"))); err == nil {
		t.Error("a refused link left a device behind")
	}
}
