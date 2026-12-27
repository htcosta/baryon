package netd

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

// socketFD is the descriptor of a socket, open for as long as the test runs.
func socketFD(t *testing.T, c net.PacketConn) int {
	t.Helper()
	rc, err := c.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var out int
	rc.Control(func(fd uintptr) { out = int(fd) })
	t.Cleanup(func() { c.Close() })
	return out
}

func TestAClientKeepsItsNetworkAcrossARestartOfTheHelper(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	if _, err := a.Open("default"); err != nil {
		t.Fatal(err)
	}
	h.restart()
	if err := call(a, Request{Op: OpTap, Network: "default", Name: "bn0123456789"}); err != nil {
		t.Fatalf("a tap after the restart: %v", err)
	}
	if !h.logged(`holds "default" again`) {
		t.Error("the network was not taken again")
	}
}

func TestANetworkIsNotTakenAgainWithoutItsSocket(t *testing.T) {
	h := start(t, goodPolicy)
	a := h.as(alice, alice)
	o, err := a.Open("default")
	if err != nil {
		t.Fatal(err)
	}
	h.restart()

	carol := h.as(1003, 1003)
	other, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	for name, fds := range map[string][]int{"no descriptor": nil, "a socket of their own": {socketFD(t, other)}} {
		resp, _, err := carol.exchange(Request{Op: OpOpen, Network: "default", Lease: true}, fds)
		if err != nil || resp.OK || resp.Code != CodeDenied {
			t.Errorf("%s: %+v %v", name, resp, err)
		}
	}
	if err := call(carol, Request{Op: OpTap, Network: "default", Name: "bn0123456789"}); !errors.Is(err, ErrDenied) {
		t.Errorf("a tap on a network that is not theirs: %v", err)
	}
	// and a descriptor with a request that takes none ends the connection
	if _, _, err := carol.exchange(Request{Op: OpNetworks}, []int{socketFD(t, o.DHCP)}); err == nil {
		t.Error("a descriptor the helper did not ask for was accepted")
	}
}

func TestOnlyASocketOfTheDHCPPortProvesANetwork(t *testing.T) {
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := c.(*net.UDPConn).File()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	defer f.Close()
	if (SysSystem{}).OwnsDHCP(f, "lo") {
		t.Error("a socket on another port was taken for the helper's")
	}
}
