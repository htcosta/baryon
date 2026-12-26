package portfwd

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// echoServer is the "guest": it answers every line with "echo: <line>".
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					fmt.Fprintf(c, "echo: %s\n", sc.Text())
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func TestTCPIsRelayedBothWays(t *testing.T) {
	target, listen := echoServer(t), freeAddr(t)
	f, err := Start([]Mapping{{Proto: "tcp", Listen: listen, Target: target}}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := net.Dial("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintln(c, "hello")
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || got != "echo: hello\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAHalfClosedClientStillGetsTheReply(t *testing.T) {
	// A client that sends and then closes its write side (like `nc`) must still read the answer.
	target, listen := echoServer(t), freeAddr(t)
	f, _ := Start([]Mapping{{Proto: "tcp", Listen: listen, Target: target}}, t.Logf)
	defer f.Close()
	c, _ := net.Dial("tcp", listen)
	defer c.Close()
	fmt.Fprintln(c, "once")
	c.(*net.TCPConn).CloseWrite()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "echo: once\n" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestAGuestThatIsNotListeningClosesTheConnection(t *testing.T) {
	listen := freeAddr(t)
	f, _ := Start([]Mapping{{Proto: "tcp", Listen: listen, Target: freeAddr(t)}}, t.Logf)
	defer f.Close()
	c, err := net.Dial("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("read = %v, want the connection to be closed", err)
	}
}

func TestAPortAlreadyTakenFailsTheWholeStartAndBindsNothing(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	free := freeAddr(t)
	_, err = Start([]Mapping{
		{Proto: "tcp", Listen: free, Target: "127.0.0.1:1"},
		{Proto: "tcp", Listen: taken.Addr().String(), Target: "127.0.0.1:1"},
	}, t.Logf)
	if err == nil || !strings.Contains(err.Error(), taken.Addr().String()) {
		t.Fatalf("err = %v", err)
	}
	// The first mapping must have been released again.
	ln, err := net.Listen("tcp", free)
	if err != nil {
		t.Fatalf("the first mapping was left bound: %v", err)
	}
	ln.Close()
}

func TestCloseEndsRelayedConnectionsAndTheListener(t *testing.T) {
	target, listen := echoServer(t), freeAddr(t)
	f, _ := Start([]Mapping{{Proto: "tcp", Listen: listen, Target: target}}, t.Logf)
	c, _ := net.Dial("tcp", listen)
	defer c.Close()
	fmt.Fprintln(c, "x")
	r := bufio.NewReader(c)
	r.ReadString('\n')

	done := make(chan struct{})
	go func() { f.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return while a connection was open")
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := r.ReadByte(); err == nil {
		t.Error("the relayed connection stayed open")
	}
	if _, err := net.DialTimeout("tcp", listen, time.Second); err == nil {
		t.Error("the port is still open")
	}
	f.Close() // twice is harmless
}

func TestUDPIsRelayedPerPeer(t *testing.T) {
	srv, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, peer, err := srv.ReadFrom(buf)
			if err != nil {
				return
			}
			srv.WriteTo(append([]byte("echo: "), buf[:n]...), peer)
		}
	}()
	probe, _ := net.ListenPacket("udp", "127.0.0.1:0")
	listen := probe.LocalAddr().String()
	probe.Close()
	f, err := Start([]Mapping{{Proto: "udp", Listen: listen, Target: srv.LocalAddr().String()}}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	for _, msg := range []string{"one", "two"} { // two peers, each gets its own answer
		c, err := net.Dial("udp", listen)
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte(msg))
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 100)
		n, err := c.Read(buf)
		c.Close()
		if err != nil || string(buf[:n]) != "echo: "+msg {
			t.Fatalf("%s: got %q, %v", msg, buf[:n], err)
		}
	}
}

func TestUnknownProtocolIsRefused(t *testing.T) {
	if _, err := Start([]Mapping{{Proto: "sctp", Listen: "127.0.0.1:0", Target: "127.0.0.1:1"}}, nil); err == nil {
		t.Fatal("expected an error")
	}
}
