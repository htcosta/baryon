package qmp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const greeting = `{"QMP":{"version":{"qemu":{"micro":4,"minor":1,"major":11},"package":""},"capabilities":["oob"]}}`

// fakeQEMU is the server side of a QMP connection.
type fakeQEMU struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
}

func (f *fakeQEMU) send(line string) {
	f.t.Helper()
	if _, err := f.conn.Write([]byte(line + "\n")); err != nil {
		f.t.Errorf("fake send: %v", err)
	}
}

func (f *fakeQEMU) recv() map[string]any {
	f.t.Helper()
	line, err := f.r.ReadBytes('\n')
	if err != nil {
		f.t.Errorf("fake recv: %v", err)
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		f.t.Errorf("fake recv: %v: %s", err, line)
	}
	return m
}

// handshake plays QEMU's side of the greeting and capability negotiation.
func (f *fakeQEMU) handshake() {
	f.send(greeting)
	if m := f.recv(); m["execute"] != "qmp_capabilities" {
		f.t.Errorf("first command = %v, want qmp_capabilities", m)
	}
	f.send(`{"return":{}}`)
}

func id(m map[string]any) string { b, _ := json.Marshal(m["id"]); return string(b) }

// connect returns a Client whose peer is a fakeQEMU running handshake in the background.
func connect(t *testing.T) (*Client, *fakeQEMU) {
	t.Helper()
	cc, sc := net.Pipe()
	f := &fakeQEMU{t: t, conn: sc, r: bufio.NewReader(sc)}
	go f.handshake()
	c, err := New(context.Background(), cc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); sc.Close() })
	return c, f
}

func TestHandshakeAndExecute(t *testing.T) {
	c, f := connect(t)
	if c.Version != "11.1.4" {
		t.Errorf("Version = %q", c.Version)
	}
	go func() {
		m := f.recv()
		if m["execute"] != "query-status" {
			t.Errorf("got %v", m)
		}
		f.send(`{"return":{"status":"running","running":true},"id":` + id(m) + `}`)
	}()
	var st struct {
		Status  string `json:"status"`
		Running bool   `json:"running"`
	}
	if err := c.Execute(context.Background(), "query-status", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.Status != "running" || !st.Running {
		t.Errorf("status = %+v", st)
	}
}

func TestExecuteSendsArguments(t *testing.T) {
	c, f := connect(t)
	got := make(chan map[string]any, 1)
	go func() {
		m := f.recv()
		got <- m
		f.send(`{"return":{},"id":` + id(m) + `}`)
	}()
	args := map[string]any{"id": "cd0", "force": true}
	if err := c.Execute(context.Background(), "eject", args, nil); err != nil {
		t.Fatal(err)
	}
	m := <-got
	a, _ := m["arguments"].(map[string]any)
	if m["execute"] != "eject" || a["id"] != "cd0" || a["force"] != true {
		t.Errorf("request = %v", m)
	}
}

func TestQEMUErrorReply(t *testing.T) {
	c, f := connect(t)
	go func() {
		m := f.recv()
		f.send(`{"error":{"class":"GenericError","desc":"Device 'cd0' not found"},"id":` + id(m) + `}`)
	}()
	err := c.Execute(context.Background(), "eject", nil, nil)
	var qe *Error
	if !errors.As(err, &qe) || qe.Class != "GenericError" || !strings.Contains(qe.Desc, "cd0") {
		t.Fatalf("err = %v, want *Error with class and desc", err)
	}
}

func TestRepliesMatchedByIDOutOfOrder(t *testing.T) {
	c, f := connect(t)
	go func() {
		a, b := f.recv(), f.recv()
		// Answer in reverse order, tagging each reply with its command name.
		f.send(`{"return":"` + b["execute"].(string) + `","id":` + id(b) + `}`)
		f.send(`{"return":"` + a["execute"].(string) + `","id":` + id(a) + `}`)
	}()
	var wg sync.WaitGroup
	results := map[string]string{}
	var mu sync.Mutex
	for _, cmd := range []string{"cmd-a", "cmd-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out string
			if err := c.Execute(context.Background(), cmd, nil, &out); err != nil {
				t.Error(err)
			}
			mu.Lock()
			results[cmd] = out
			mu.Unlock()
		}()
	}
	wg.Wait()
	if results["cmd-a"] != "cmd-a" || results["cmd-b"] != "cmd-b" {
		t.Errorf("replies crossed: %v", results)
	}
}

func TestEventsInOrderAndFinalEventSurvivesClose(t *testing.T) {
	c, f := connect(t)
	f.send(`{"event":"RESET","data":{"guest":true},"timestamp":{"seconds":100,"microseconds":5}}`)
	f.send(`{"event":"SHUTDOWN","data":{"guest":true,"reason":"guest-shutdown"},"timestamp":{"seconds":101,"microseconds":0}}`)
	f.conn.Close() // QEMU exits right after SHUTDOWN

	var names []string
	timeout := time.After(5 * time.Second)
loop:
	for {
		select {
		case e, ok := <-c.Events():
			if !ok {
				break loop
			}
			names = append(names, e.Name)
			if e.Name == "RESET" && (e.Timestamp.Unix() != 100 || !strings.Contains(string(e.Data), `"guest":true`)) {
				t.Errorf("event = %+v", e)
			}
		case <-timeout:
			t.Fatal("events channel not closed")
		}
	}
	if strings.Join(names, ",") != "RESET,SHUTDOWN" {
		t.Errorf("events = %v, want RESET,SHUTDOWN", names)
	}
	<-c.Done()
	if !errors.Is(c.Err(), ErrClosed) {
		t.Errorf("Err() = %v, want ErrClosed", c.Err())
	}
}

func TestSlowEventReaderDoesNotBlockCommands(t *testing.T) {
	c, f := connect(t)
	go func() {
		for range 50 {
			f.send(`{"event":"VNC_CONNECTED","data":{},"timestamp":{"seconds":1,"microseconds":0}}`)
		}
		m := f.recv()
		f.send(`{"return":{},"id":` + id(m) + `}`)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Execute(ctx, "query-status", nil, nil); err != nil { // nobody reads Events()
		t.Fatal(err)
	}
}

func TestContextCancelLeavesClientUsable(t *testing.T) {
	c, f := connect(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	go func() {
		slow := f.recv() // answered only after the caller gave up
		fast := f.recv()
		f.send(`{"return":{},"id":` + id(fast) + `}`)
		time.Sleep(100 * time.Millisecond)
		f.send(`{"return":{},"id":` + id(slow) + `}`) // the late reply must be ignored
		last := f.recv()
		f.send(`{"return":"last","id":` + id(last) + `}`)
	}()
	if err := c.Execute(ctx, "slow", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if err := c.Execute(context.Background(), "fast", nil, nil); err != nil {
		t.Fatalf("client unusable after a canceled command: %v", err)
	}
	// Only answered after the late reply was delivered, so this also proves it did no harm.
	var out string
	if err := c.Execute(context.Background(), "last", nil, &out); err != nil || out != "last" {
		t.Fatalf("after late reply: %q, %v", out, err)
	}
}

func TestConnectionLostDuringExecute(t *testing.T) {
	c, f := connect(t)
	go func() { f.recv(); f.conn.Close() }()
	if err := c.Execute(context.Background(), "query-status", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
	if err := c.Execute(context.Background(), "again", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("err after close = %v, want ErrClosed", err)
	}
}

func TestCloseReleasesEventPump(t *testing.T) {
	c, f := connect(t)
	f.send(`{"event":"RESET","data":{},"timestamp":{"seconds":1,"microseconds":0}}`)
	time.Sleep(50 * time.Millisecond) // let the pump block on an unread channel
	c.Close()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed after Close")
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-c.Events():
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("event pump goroutine leaked after Close")
		}
	}
}

func TestHandshakeFailures(t *testing.T) {
	tests := []struct {
		name   string
		server func(f *fakeQEMU)
		want   string
	}{
		{"not QMP", func(f *fakeQEMU) { f.send(`{"hello":"world"}`) }, "no greeting"},
		{"capabilities refused", func(f *fakeQEMU) {
			f.send(greeting)
			f.recv()
			f.send(`{"error":{"class":"CommandNotFound","desc":"nope"}}`)
		}, "negotiate"},
		{"server hangs up", func(f *fakeQEMU) { f.conn.Close() }, "read greeting"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cc, sc := net.Pipe()
			defer cc.Close()
			go tc.server(&fakeQEMU{t: t, conn: sc, r: bufio.NewReader(sc)})
			_, err := New(context.Background(), cc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestHandshakeTimeout(t *testing.T) {
	cc, sc := net.Pipe() // the server never speaks
	defer cc.Close()
	defer sc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := New(ctx, cc); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestDialUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "qmp.sock")
	if len(sock) > 100 {
		t.Skip("temp dir path too long for a unix socket")
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		(&fakeQEMU{t: t, conn: conn, r: bufio.NewReader(conn)}).handshake()
	}()
	c, err := Dial(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Version != "11.1.4" {
		t.Errorf("Version = %q", c.Version)
	}
	if _, err := Dial(context.Background(), filepath.Join(filepath.Dir(sock), "missing.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Dial(missing) err = %v", err)
	}
}
