//go:build privileged

package network

import (
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// These tests drive the real netlink and nftables code, so they need root (CAP_NET_ADMIN) and
// /dev/net/tun:
//
//	sudo -E env "PATH=$PATH" go test -tags privileged -run TestSysHost -v ./internal/network
//
// Every test works inside a network namespace of its own, so nothing on the host is touched.

// inNewNetns moves the calling thread into a fresh network namespace for the rest of the test.
// The SysHost calls must run on this thread: they do not start goroutines.
func inNewNetns(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	runtime.LockOSThread()
	if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		t.Skipf("cannot create a network namespace: %v", err)
	}
	// The thread is left in the new namespace on purpose and is never unlocked, so the Go
	// runtime discards it when the test goroutine ends instead of reusing it.
}

func TestSysHostBridgeAndTap(t *testing.T) {
	inNewNetns(t)
	h := SysHost{}
	gw := netip.MustParsePrefix("10.88.0.1/24")

	created, err := h.EnsureBridge("baryon0", gw)
	if err != nil || !created {
		t.Fatalf("EnsureBridge = %v, %v", created, err)
	}
	if created, err = h.EnsureBridge("baryon0", gw); err != nil || created {
		t.Fatalf("second EnsureBridge = %v, %v; want it to be idempotent", created, err)
	}
	link, err := netlink.LinkByName("baryon0")
	if err != nil {
		t.Fatal(err)
	}
	addrs, _ := netlink.AddrList(link, netlink.FAMILY_V4)
	if len(addrs) != 1 || addrs[0].IPNet.String() != "10.88.0.1/24" {
		t.Errorf("addresses = %v", addrs)
	}
	if link.Attrs().Flags&1 == 0 { // net.FlagUp
		t.Error("bridge is not up")
	}
	if err := h.CheckBridge("baryon0"); err != nil {
		t.Errorf("CheckBridge: %v", err)
	}
	if err := h.CheckBridge("missing0"); err == nil {
		t.Error("CheckBridge accepted a bridge that does not exist")
	}

	tap := TapName("default", "web")
	for i := 0; i < 2; i++ { // twice: a tap left by an earlier run is reused
		if err := h.EnsureTap(tap, "baryon0"); err != nil {
			t.Fatalf("EnsureTap #%d: %v", i, err)
		}
	}
	tl, err := netlink.LinkByName(tap)
	if err != nil {
		t.Fatal(err)
	}
	if tl.Attrs().MasterIndex != link.Attrs().Index {
		t.Errorf("tap master = %d, want the bridge (%d)", tl.Attrs().MasterIndex, link.Attrs().Index)
	}
	if err := h.DeleteTap(tap); err != nil {
		t.Fatal(err)
	}
	if err := h.DeleteTap(tap); err != nil {
		t.Errorf("deleting a missing tap: %v", err)
	}
	if err := h.DeleteBridge("baryon0"); err != nil {
		t.Fatal(err)
	}
	if _, err := netlink.LinkByName("baryon0"); err == nil {
		t.Error("bridge still exists")
	}
}

func TestSysHostNAT(t *testing.T) {
	inNewNetns(t)
	h := SysHost{}
	rules := []NATRule{{Subnet: netip.MustParsePrefix("10.88.0.0/24"), Bridge: "baryon0"}, {Subnet: netip.MustParsePrefix("10.89.0.0/24"), Bridge: "baryon1"}}

	for i := 0; i < 2; i++ { // applying the same rules twice must not duplicate them
		if err := h.SetNAT(rules); err != nil {
			t.Fatalf("SetNAT #%d: %v", i, err)
		}
	}
	c, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := c.ListTableOfFamily(natTable, nftables.TableFamilyIPv4)
	if err != nil {
		t.Fatalf("table not found: %v", err)
	}
	chains, _ := c.ListChains()
	var post *nftables.Chain
	for _, ch := range chains {
		if ch.Table.Name == tbl.Name && ch.Name == "postrouting" {
			post = ch
		}
	}
	if post == nil {
		t.Fatal("postrouting chain missing")
	}
	got, err := c.GetRules(tbl, post)
	if err != nil || len(got) != 2 {
		t.Fatalf("rules = %d, %v; want 2", len(got), err)
	}
	if b, _ := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); string(b) != "1\n" {
		t.Errorf("ip_forward = %q", b)
	}

	if err := h.SetNAT(rules[:1]); err != nil { // dropping a network removes its rule
		t.Fatal(err)
	}
	if got, _ := c.GetRules(tbl, post); len(got) != 1 {
		t.Errorf("after shrinking: %d rules, want 1", len(got))
	}
	if err := h.SetNAT(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTableOfFamily(natTable, nftables.TableFamilyIPv4); err == nil {
		t.Error("table survived SetNAT(nil)")
	}
	if err := h.SetNAT(nil); err != nil {
		t.Errorf("removing what is not there: %v", err)
	}
}

// TestSysHostIsolation applies the rules of an isolated network to the kernel and reads them back: the kernel refuses a
// rule it does not understand, so this is what shows that the expressions are right. Moving packets through them needs two
// namespaces and is for the test of the whole host (docs/host-testing.md).
func TestSysHostIsolation(t *testing.T) {
	inNewNetns(t)
	h := SysHost{}
	rules := []NATRule{
		{Subnet: netip.MustParsePrefix("10.88.0.0/24"), Bridge: "baryon0", Isolated: true},
		{Subnet: netip.MustParsePrefix("10.89.0.0/24"), Bridge: "baryon1"},
	}
	for i := 0; i < 2; i++ { // again: the rules are replaced, not added to
		if err := h.SetNAT(rules); err != nil {
			t.Fatalf("SetNAT #%d: %v", i, err)
		}
	}
	c, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := c.ListTableOfFamily(natTable, nftables.TableFamilyIPv4)
	if err != nil {
		t.Fatal(err)
	}
	chains, _ := c.ListChains()
	want := map[string]int{"postrouting": 2, "input": 6, "forward": 2}
	for _, ch := range chains {
		if ch.Table.Name != tbl.Name {
			continue
		}
		got, err := c.GetRules(tbl, ch)
		if err != nil || len(got) != want[ch.Name] {
			t.Errorf("chain %s: %d rules, %v; want %d", ch.Name, len(got), err, want[ch.Name])
		}
		delete(want, ch.Name)
	}
	if len(want) != 0 {
		t.Errorf("chains missing: %v", want)
	}
	if err := h.SetNAT([]NATRule{{Subnet: netip.MustParsePrefix("10.88.0.0/24"), Bridge: "baryon0"}}); err != nil {
		t.Fatal(err) // isolation switched off again: no rule is left that drops
	}
	for _, ch := range chains {
		if ch.Table.Name == tbl.Name && ch.Name != "postrouting" {
			if got, _ := c.GetRules(tbl, ch); len(got) != 0 {
				t.Errorf("chain %s kept %d rules after isolation was switched off", ch.Name, len(got))
			}
		}
	}
}

// TestSysHostSetTapOwner gives a tap to a user and reads the owner back: a QEMU that runs as that user can then open it.
func TestSysHostSetTapOwner(t *testing.T) {
	inNewNetns(t)
	h := SysHost{}
	if _, err := h.EnsureBridge("baryon0", netip.MustParsePrefix("10.88.0.1/24")); err != nil {
		t.Fatal(err)
	}
	if err := h.EnsureTap("tapown", "baryon0"); err != nil {
		t.Fatal(err)
	}
	if err := SetTapOwner("tapown", 4242, 4343); err != nil {
		t.Fatalf("SetTapOwner: %v", err)
	}
	link, err := netlink.LinkByName("tapown")
	if err != nil {
		t.Fatal(err)
	}
	tap, ok := link.(*netlink.Tuntap)
	if !ok || tap.Owner != 4242 || tap.Group != 4343 {
		t.Fatalf("the tap is %#v: want owner 4242 and group 4343", link)
	}
	if err := SetTapOwner("nosuchtap", 1, 1); err == nil {
		t.Error("a tap that does not exist was given to somebody")
	}
}

// TestSysHostContainerLink joins a "container" (a process in a network namespace of its own) to a bridge and
// looks at both sides: the host end on the bridge, and eth0 inside the namespace with its address, a default
// route and lo up. It then checks the cases the daemon relies on: a second call for a link that exists, a
// bridge that was made anew since, and the host end going away with the container's namespace.
func TestSysHostContainerLink(t *testing.T) {
	inNewNetns(t)
	h := SysHost{}
	gw := netip.MustParsePrefix("10.88.0.1/24")
	if _, err := h.EnsureBridge("baryon0", gw); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "120")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a process in a network namespace: %v", err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	link := ContainerLink{
		HostIf: TapName("default", "c1"), Bridge: "baryon0", PID: cmd.Process.Pid, IfName: "eth0",
		MAC: "52:54:00:aa:bb:cc", Addr: netip.MustParsePrefix("10.88.0.2/24"), Gateway: gw.Addr(),
	}
	if err := h.EnsureContainerLink(link); err != nil {
		t.Fatalf("EnsureContainerLink: %v", err)
	}

	br, _ := netlink.LinkByName("baryon0")
	host, err := netlink.LinkByName(link.HostIf)
	if err != nil {
		t.Fatalf("the host end is missing: %v", err)
	}
	if host.Attrs().MasterIndex != br.Attrs().Index || host.Attrs().Flags&1 == 0 {
		t.Errorf("host end: master %d (want %d), flags %v", host.Attrs().MasterIndex, br.Attrs().Index, host.Attrs().Flags)
	}

	ns, err := netns.GetFromPid(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	inside, err := netlink.NewHandleAt(ns)
	if err != nil {
		t.Fatal(err)
	}
	defer inside.Close()
	eth0, err := inside.LinkByName("eth0")
	if err != nil {
		t.Fatalf("no eth0 in the container: %v", err)
	}
	if eth0.Attrs().HardwareAddr.String() != link.MAC || eth0.Attrs().Flags&1 == 0 {
		t.Errorf("eth0: mac %s, flags %v", eth0.Attrs().HardwareAddr, eth0.Attrs().Flags)
	}
	addrs, _ := inside.AddrList(eth0, netlink.FAMILY_V4)
	if len(addrs) != 1 || addrs[0].IPNet.String() != "10.88.0.2/24" {
		t.Errorf("eth0 addresses = %v", addrs)
	}
	routes, _ := inside.RouteList(eth0, netlink.FAMILY_V4)
	hasDefault := false
	for _, r := range routes {
		if (r.Dst == nil || r.Dst.String() == "0.0.0.0/0") && r.Gw.String() == "10.88.0.1" {
			hasDefault = true
		}
	}
	if !hasDefault {
		t.Errorf("no default route via the gateway: %v", routes)
	}
	if lo, err := inside.LinkByName("lo"); err != nil || lo.Attrs().Flags&1 == 0 {
		t.Errorf("lo is not up: %v", err)
	}

	// Again for a link that exists: fine, and nothing is added a second time.
	if err := h.EnsureContainerLink(link); err != nil {
		t.Fatalf("second EnsureContainerLink: %v", err)
	}
	if addrs, _ := inside.AddrList(eth0, netlink.FAMILY_V4); len(addrs) != 1 {
		t.Errorf("addresses after the second call: %v", addrs)
	}

	// A daemon restart may make the bridge anew: the host end is enslaved to the new one.
	if err := h.DeleteBridge("baryon0"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.EnsureBridge("baryon0", gw); err != nil {
		t.Fatal(err)
	}
	if err := h.EnsureContainerLink(link); err != nil {
		t.Fatalf("EnsureContainerLink on a new bridge: %v", err)
	}
	br, _ = netlink.LinkByName("baryon0")
	host, _ = netlink.LinkByName(link.HostIf)
	if host.Attrs().MasterIndex != br.Attrs().Index {
		t.Errorf("host end not on the new bridge: master %d, want %d", host.Attrs().MasterIndex, br.Attrs().Index)
	}

	// A container that cannot be reached leaves nothing behind.
	bad := link
	bad.HostIf, bad.PID = TapName("default", "c2"), 1<<30
	if err := h.EnsureContainerLink(bad); err == nil {
		t.Error("a missing process was accepted")
	}
	if _, err := netlink.LinkByName(bad.HostIf); err == nil {
		t.Error("a failed link left its host end behind")
	}

	// The host end goes with the container's namespace, which lives as long as anything holds it open: the
	// handles this test took to look inside have to go first.
	inside.Close()
	ns.Close()
	cmd.Process.Kill()
	cmd.Wait()
	for i := 0; i < 50; i++ {
		if _, err := netlink.LinkByName(link.HostIf); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the host end outlived the container's namespace")
}
