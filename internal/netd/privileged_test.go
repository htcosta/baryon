//go:build privileged && linux

package netd

import (
	"fmt"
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

	"github.com/htcosta/baryon/internal/network"
)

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
	a := startCaller(t, sock, ptUser1, "hold", "BARYON_NAME=web1")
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
	a := startCaller(t, sock, ptUser1, "link-own", "BARYON_NAME=c1")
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
		c := startCaller(t, sock, ptUser1, "link-pid", "BARYON_NAME=x1", fmt.Sprintf("BARYON_PID=%d", p))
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
