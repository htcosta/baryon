package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mdlayher/vsock"
)

// The real transport needs a vsock stack: a guest, or a host with the vsock_loopback module.
// Elsewhere this skips, and the vsock path is covered only by a run in a real guest.
func TestVsockLoopback(t *testing.T) {
	l, err := Listen()
	if err != nil {
		t.Skipf("no vsock support here: %v", err)
	}
	defer l.Close()
	go (&Server{}).Serve(l)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Dial(ctx, vsock.Local)
	if err != nil {
		t.Skipf("cannot connect over local vsock: %v", err)
	}
	var out lockedBuffer
	exit, err := Run(ctx, NewStreamConn(c), Request{Argv: []string{"echo", "over vsock"}}, IO{Stdout: &out})
	if err != nil || exit.Code != 0 || strings.TrimSpace(out.String()) != "over vsock" {
		t.Fatalf("got %q %+v %v", out.String(), exit, err)
	}
}

func TestFromHostPeer(t *testing.T) {
	if FromHostPeer(&vsock.Addr{ContextID: 7, Port: 1}) {
		t.Fatal("another guest was accepted")
	}
	if !FromHostPeer(&vsock.Addr{ContextID: vsock.Host, Port: 1}) {
		t.Fatal("the host was refused")
	}
	if FromHostPeer(&fakeAddr{}) {
		t.Fatal("a non-vsock address was accepted")
	}
}

type fakeAddr struct{}

func (*fakeAddr) Network() string { return "unix" }
func (*fakeAddr) String() string  { return "x" }
