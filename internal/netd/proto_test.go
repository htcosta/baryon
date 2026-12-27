package netd

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pair(t *testing.T) (a, b *net.UnixConn) {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "bnnd")
	if err != nil {
		dir = t.TempDir()
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan *net.UnixConn, 1)
	go func() { c, _ := l.AcceptUnix(); done <- c }()
	a, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	b = <-done
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func TestAFrameCarriesDescriptors(t *testing.T) {
	a, b := pair(t)
	f1, _ := os.CreateTemp(t.TempDir(), "one")
	f1.WriteString("first")
	f2, _ := os.CreateTemp(t.TempDir(), "two")
	f2.WriteString("second")
	if err := writeMsg(a, Response{OK: true, Name: "x", FDs: []string{"a", "b"}}, []*os.File{f1, f2}); err != nil {
		t.Fatal(err)
	}
	var got Response
	files, err := readMsg(b, &got, 2)
	if err != nil || !got.OK || got.Name != "x" || len(files) != 2 {
		t.Fatalf("%+v %v %d files", got, err, len(files))
	}
	for i, want := range []string{"first", "second"} {
		buf := make([]byte, 16)
		n, _ := files[i].ReadAt(buf, 0)
		if string(buf[:n]) != want {
			t.Errorf("descriptor %d reads %q, want %q", i, buf[:n], want)
		}
		files[i].Close()
	}
}

// A client cannot make the helper hold files for it: descriptors with a request are refused, and closed.
func TestDescriptorsWithARequestAreRefused(t *testing.T) {
	a, b := pair(t)
	f, _ := os.CreateTemp(t.TempDir(), "x")
	if err := writeMsg(a, Request{Op: OpNetworks}, []*os.File{f}); err != nil {
		t.Fatal(err)
	}
	var req Request
	files, err := readMsg(b, &req, 0)
	if err == nil || !strings.Contains(err.Error(), "descriptors") || len(files) != 0 {
		t.Errorf("got %v, %d files kept", err, len(files))
	}
}

func TestFramesThatAreNotAcceptable(t *testing.T) {
	for name, send := range map[string]func(*net.UnixConn){
		"too large": func(c *net.UnixConn) { var h [4]byte; binary.BigEndian.PutUint32(h[:], maxFrame+1); c.Write(h[:]) },
		"empty":     func(c *net.UnixConn) { c.Write([]byte{0, 0, 0, 0}) },
		"not json":  func(c *net.UnixConn) { c.Write(append([]byte{0, 0, 0, 3}, "abc"...)) },
		"unknown field": func(c *net.UnixConn) {
			body := `{"op":"networks","admin":true}`
			c.Write(append([]byte{0, 0, 0, byte(len(body))}, body...))
		},
	} {
		a, b := pair(t)
		send(a)
		var req Request
		if _, err := readMsg(b, &req, 0); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	a, b := pair(t)
	a.Close()
	var req Request
	if _, err := readMsg(b, &req, 0); err == nil {
		t.Error("a closed connection is an error to read")
	}
}
