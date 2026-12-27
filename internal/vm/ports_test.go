package vm

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/network"
)

// noHost is a network.Host that does nothing: these tests are about what the daemon does with ports,
// not about the kernel.
type noHost struct{}

func (noHost) EnsureBridge(string, netip.Prefix) (bool, error) { return true, nil }
func (noHost) CheckBridge(string) error                        { return nil }
func (noHost) DeleteBridge(string) error                       { return nil }
func (noHost) EnsureTap(string, string) error                  { return nil }
func (noHost) DeleteTap(string) error                          { return nil }
func (noHost) EnsureContainerLink(network.ContainerLink) error { return nil }
func (noHost) SetNAT([]network.NATRule) error                  { return nil }

// loopbackNetworks is a nat network whose "guest" addresses (127.77.0.x) are on this machine, so a test
// can stand a service up where the instance would be.
func loopbackNetworks(t *testing.T, mode string) *network.Networks {
	t.Helper()
	dir := t.TempDir()
	n := network.New(network.Config{
		Networks: map[string]config.Network{"lab": {Mode: mode, Subnet: "127.77.0.0/24", Bridge: "lab0"}},
		Dir:      dir, Host: noHost{}, ResolvConf: filepath.Join(dir, "none"), Logf: t.Logf,
		ListenDHCP: func(string) (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") },
		ListenDNS: func(netip.Addr) (net.PacketConn, net.Listener, error) {
			u, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				return nil, nil, err
			}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			return u, l, err
		},
	})
	n.Start()
	t.Cleanup(n.Close)
	return n
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return uint16(l.Addr().(*net.TCPAddr).Port)
}

func (e *env) addWithPorts(t *testing.T, name, networkName string, ports ...string) {
	t.Helper()
	e.add(t, name, false, false)
	inst, _ := e.m.store.Get(name)
	inst.Network, inst.Ports = networkName, ports
	if err := e.m.store.Save(inst); err != nil {
		t.Fatal(err)
	}
}

func TestPortsOnTheUserNetworkAreQEMUsHostForwards(t *testing.T) {
	e := newEnv(t, "")
	port := freePort(t)
	e.addWithPorts(t, "web1", "user", fmt.Sprintf("%d:80", port), "0.0.0.0:5353:53/udp")
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	log := e.fakeLogText()
	want := fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:80,hostfwd=udp:0.0.0.0:5353-:53", port)
	if !strings.Contains(log, want) {
		t.Fatalf("QEMU was not given %q:\n%s", want, log)
	}
	if _, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		t.Error("the daemon listens on a port QEMU is to forward")
	}
}

func TestPortsOnABaryonNetworkAreRelayedByTheDaemonToTheInstance(t *testing.T) {
	e := newEnv(t, "")
	e.m.cfg.Networks = loopbackNetworks(t, config.ModeNAT)
	port := freePort(t)
	e.addWithPorts(t, "web1", "lab", fmt.Sprintf("%d:8080", port))

	// The "guest": the instance's lease is the first address of the network after the gateway.
	guest, err := net.Listen("tcp", "127.77.0.2:8080")
	if err != nil {
		t.Skipf("cannot listen on 127.77.0.2: %v", err)
	}
	defer guest.Close()
	go func() {
		for {
			c, err := guest.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); fmt.Fprintln(c, "hello from the guest") }()
		}
	}()

	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if addr, _ := e.m.cfg.Networks.Addr("lab", "web1"); addr.String() != "127.77.0.2" {
		t.Fatalf("the instance got %v: the test's guest is in the wrong place", addr)
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := bufio.NewReader(c).ReadString('\n')
	c.Close()
	if err != nil || got != "hello from the guest\n" {
		t.Fatalf("got %q, %v", got, err)
	}

	// Stopping the instance closes the port.
	if _, err := e.m.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the port to close", func() bool {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}

func TestAPortThatIsTakenStopsTheInstanceFromStartingAndLeavesNothing(t *testing.T) {
	e := newEnv(t, "")
	e.m.cfg.Networks = loopbackNetworks(t, config.ModeNAT)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	e.addWithPorts(t, "web1", "lab", fmt.Sprintf("%d:80", taken.Addr().(*net.TCPAddr).Port))
	err = e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "publish") {
		t.Fatalf("err = %v", err)
	}
	if e.m.isRunning("web1") {
		t.Error("the instance is recorded as running")
	}
	if _, err := os.Stat(filepath.Join(e.m.runtimeDir("web1"), "pid")); err == nil {
		t.Error("QEMU was started although the port was not available")
	}
}

func TestPortsCannotBePublishedOnABridgedNetwork(t *testing.T) {
	e := newEnv(t, "")
	e.m.cfg.Networks = loopbackNetworks(t, config.ModeBridged)
	e.addWithPorts(t, "web1", "lab", fmt.Sprintf("%d:80", freePort(t)))
	err := e.m.Start(context.Background(), "web1")
	if err == nil || !strings.Contains(err.Error(), "bridged") {
		t.Fatalf("err = %v: it should say why and what to do", err)
	}
}

func TestPortsReachAGuestTakenOverByTheNextDaemon(t *testing.T) {
	e := newEnv(t, "")
	e.m.cfg.Networks = loopbackNetworks(t, config.ModeNAT)
	port := freePort(t)
	e.addWithPorts(t, "web1", "lab", fmt.Sprintf("%d:8080", port))
	guest, err := net.Listen("tcp", "127.77.0.2:8080")
	if err != nil {
		t.Skipf("cannot listen on 127.77.0.2: %v", err)
	}
	defer guest.Close()
	go func() {
		for {
			c, err := guest.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); fmt.Fprintln(c, "still here") }()
		}
	}()
	e.m.Start(context.Background(), "web1")
	e.m.Release() // closes the first daemon's listener

	next := e.successor(t)
	next.cfg.Networks = e.m.cfg.Networks
	if got := next.Adopt(context.Background()); len(got) != 1 {
		t.Fatalf("adopted %v", got)
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("the next daemon does not publish the port: %v", err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got, err := bufio.NewReader(c).ReadString('\n'); err != nil || got != "still here\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}
