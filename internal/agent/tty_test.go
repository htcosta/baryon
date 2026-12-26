package agent

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pipeIn is a Reader the test feeds by hand, like a keyboard.
type pipeIn struct{ r *io.PipeReader }

func newPipeIn() (*pipeIn, *io.PipeWriter) {
	r, w := io.Pipe()
	return &pipeIn{r}, w
}

func (p *pipeIn) Read(b []byte) (int, error) { return p.r.Read(b) }

func TestTerminalHasATTYAndASize(t *testing.T) {
	dial := testServer(t, &Server{})
	r := run(t, dial, Request{
		Argv: []string{"sh", "-c", "tty; stty size; echo $TERM"},
		TTY:  true, Term: "vt100", Rows: 24, Cols: 80,
	}, IO{})
	if r.runErr != nil {
		t.Fatal(r.runErr)
	}
	// A terminal turns \n into \r\n.
	out := strings.ReplaceAll(r.out, "\r\n", "\n")
	if !strings.HasPrefix(out, "/dev/pts/") || !strings.Contains(out, "\n24 80\n") || !strings.HasSuffix(out, "vt100\n") {
		t.Fatalf("got %q", r.out)
	}
	if r.err != "" {
		t.Fatalf("stderr is part of the terminal stream, got %q", r.err)
	}
}

func TestTerminalIsInteractive(t *testing.T) {
	dial := testServer(t, &Server{})
	in, w := newPipeIn()
	var out lockedBuffer
	done := make(chan result, 1)
	go func() {
		done <- run(t, dial, Request{Argv: []string{"sh"}, TTY: true, Rows: 24, Cols: 80}, IO{Stdin: in, Stdout: &out})
	}()
	w.Write([]byte("echo marker-$((6*7))\n"))
	waitFor(t, func() bool { return strings.Contains(out.String(), "marker-42") }, "the shell to answer")
	w.Write([]byte("exit 3\n"))
	select {
	case r := <-done:
		if r.runErr != nil || r.exit.Code != 3 {
			t.Fatalf("got %+v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the shell did not exit")
	}
}

func TestControlCOnATerminalInterruptsTheForegroundCommand(t *testing.T) {
	dial := testServer(t, &Server{})
	in, w := newPipeIn()
	var out lockedBuffer
	done := make(chan result, 1)
	go func() {
		done <- run(t, dial, Request{Argv: []string{"sh"}, TTY: true, Rows: 24, Cols: 80}, IO{Stdin: in, Stdout: &out})
	}()
	w.Write([]byte("sleep 60\n"))
	time.Sleep(500 * time.Millisecond)
	w.Write([]byte{0x03}) // ^C: the line discipline turns it into SIGINT for the foreground group
	time.Sleep(200 * time.Millisecond)
	w.Write([]byte("echo status-$?\n")) // a shell abandons the rest of a line when ^C interrupts it, so ask separately
	waitFor(t, func() bool { return strings.Contains(out.String(), "status-130") }, "sleep to be interrupted")
	w.Write([]byte("exit\n"))
	if r := <-done; r.runErr != nil || r.exit.Code != 0 {
		t.Fatalf("got %+v", r)
	}
}

func TestTerminalResize(t *testing.T) {
	dial := testServer(t, &Server{})
	in, w := newPipeIn()
	resize := make(chan Resize, 1)
	var out lockedBuffer
	done := make(chan result, 1)
	go func() {
		done <- run(t, dial, Request{Argv: []string{"sh", "-c", "read x; stty size"}, TTY: true, Rows: 24, Cols: 80},
			IO{Stdin: in, Stdout: &out, Resize: resize})
	}()
	resize <- Resize{Rows: 33, Cols: 101}
	time.Sleep(300 * time.Millisecond)
	w.Write([]byte("\n"))
	if r := <-done; r.runErr != nil || !strings.Contains(strings.ReplaceAll(out.String(), "\r\n", "\n"), "33 101\n") {
		t.Fatalf("got %q (%+v)", out.String(), r)
	}
}

func TestDefaultShellWhenNoCommandIsGiven(t *testing.T) {
	dial := testServer(t, &Server{})
	in, w := newPipeIn()
	var out lockedBuffer
	done := make(chan result, 1)
	go func() {
		done <- run(t, dial, Request{TTY: true, Rows: 24, Cols: 80}, IO{Stdin: in, Stdout: &out})
	}()
	w.Write([]byte("echo shell-$((1+1))\nexit\n"))
	if r := <-done; r.runErr != nil || !strings.Contains(out.String(), "shell-2") {
		t.Fatalf("got %q (%+v)", out.String(), r)
	}
}

func TestEndOfInputOnATerminal(t *testing.T) {
	dial := testServer(t, &Server{})
	in, w := newPipeIn()
	var out lockedBuffer
	done := make(chan result, 1)
	go func() {
		done <- run(t, dial, Request{Argv: []string{"cat"}, TTY: true, Rows: 24, Cols: 80}, IO{Stdin: in, Stdout: &out})
	}()
	w.Write([]byte("abc\n"))
	waitFor(t, func() bool { return strings.Count(out.String(), "abc") >= 2 }, "the terminal echo and cat's output")
	w.Close() // the caller's input ended: the agent types ^D for it
	select {
	case r := <-done:
		if r.runErr != nil || r.exit.Code != 0 {
			t.Fatalf("got %+v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cat did not see end of input")
	}
}

func TestHostExceedingTheStdinWindowIsHungUp(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	dial := testServer(t, &Server{})
	fc := dial()
	defer fc.Close()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sh", "-c", "echo $$ > " + pidfile + "; exec sleep 60"}})
	fc.WriteFrame(f)
	waitFor(t, func() bool { b, _ := os.ReadFile(pidfile); return strings.HasSuffix(string(b), "\n") }, "the command to start")
	pid := readPID(t, pidfile)
	// sleep never reads, and the host ignores the window.
	chunk := bytes.Repeat([]byte("x"), MaxFrame)
	for i := 0; i < 16 && alive(pid); i++ {
		if fc.WriteFrame(Frame{Type: TypeStdin, Data: chunk}) != nil {
			break
		}
	}
	waitFor(t, func() bool { return !alive(pid) }, "the command to be stopped for exceeding the window")
}

func TestRelayCarriesACommandBetweenTwoConnections(t *testing.T) {
	dial := testServer(t, &Server{})
	// client <-> relay <-> agent: the shape of CLI <-> daemon <-> guest.
	clientEnd, relayClient := framePipe()
	r := make(chan error, 1)
	go func() { r <- Relay(relayClient, dial()) }()

	var out lockedBuffer
	exit, err := Run(t.Context(), clientEnd, Request{Argv: []string{"cat"}}, IO{Stdin: strings.NewReader("through the relay\n"), Stdout: &out})
	if err != nil || exit.Code != 0 || out.String() != "through the relay\n" {
		t.Fatalf("got %q %+v %v", out.String(), exit, err)
	}
	if err := <-r; err != nil {
		t.Fatalf("relay: %v", err)
	}
}

func TestRelayRefusesFramesAClientMayNotSend(t *testing.T) {
	dial := testServer(t, &Server{})
	clientEnd, relayClient := framePipe()
	r := make(chan error, 1)
	go func() { r <- Relay(relayClient, dial()) }()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sleep", "60"}})
	clientEnd.WriteFrame(f)
	clientEnd.WriteFrame(Frame{Type: TypeExit, Data: []byte(`{"code":0}`)}) // an agent-side frame
	select {
	case err := <-r: // the relay stops; with the guest connection closed the agent hangs up sleep
		if err == nil || !strings.Contains(err.Error(), "not one a client may send") {
			t.Fatalf("a client that sends agent frames must be reported, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("relay carried on")
	}
	clientEnd.Close()
}

func TestRelayReportsAnAgentThatVanishes(t *testing.T) {
	clientEnd, relayClient := framePipe()
	guestEnd, relayGuest := framePipe()
	r := make(chan error, 1)
	go func() { r <- Relay(relayClient, relayGuest) }()
	go func() { guestEnd.ReadFrame(); guestEnd.Close() }() // reads the request, then dies
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"true"}})
	clientEnd.WriteFrame(f)
	if err := <-r; err != ErrAgentGone {
		t.Fatalf("got %v", err)
	}
}

// framePipe returns two connected FrameConns.
func framePipe() (a, b FrameConn) {
	c1, c2 := newPipePair()
	return NewStreamConn(c1), NewStreamConn(c2)
}

type pipeEnd struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (p *pipeEnd) Close() error {
	for _, c := range p.closers {
		c.Close()
	}
	return nil
}

func newPipePair() (*pipeEnd, *pipeEnd) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	return &pipeEnd{ar, aw, []io.Closer{ar, aw}}, &pipeEnd{br, bw, []io.Closer{br, bw}}
}

func TestRelayEndsQuietlyWhenTheClientLeaves(t *testing.T) {
	dial := testServer(t, &Server{})
	clientEnd, relayClient := framePipe()
	r := make(chan error, 1)
	go func() { r <- Relay(relayClient, dial()) }()
	f, _ := NewFrame(TypeRequest, Request{Version: Version, Argv: []string{"sleep", "60"}})
	clientEnd.WriteFrame(f)
	time.Sleep(200 * time.Millisecond)
	clientEnd.Close()
	select {
	case err := <-r:
		if err != nil {
			t.Fatalf("a client leaving is not an error, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("relay did not end")
	}
}
