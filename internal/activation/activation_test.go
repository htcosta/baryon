package activation

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// passed makes a listening socket the way systemd would leave it: a descriptor that the process owns.
func passed(t *testing.T, path string) int {
	t.Helper()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f, err := l.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestAPassedSocketServesAndStaysWhenClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.sock")
	l, err := listener(path, env(map[string]string{"LISTEN_PID": "42", "LISTEN_FDS": "1"}), 42, passed(t, path))
	if err != nil || l == nil {
		t.Fatalf("%v, %v", l, err)
	}
	go func() {
		if c, err := l.Accept(); err == nil {
			c.Close()
		}
	}()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	l.Close()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the socket of the .socket unit was removed: %v", err)
	}
}

func TestNoSocketWasPassed(t *testing.T) {
	for name, m := range map[string]map[string]string{
		"no variables":      {},
		"another process's": {"LISTEN_PID": "41", "LISTEN_FDS": "1"},
	} {
		if l, err := listener("/nowhere", env(m), 42, -1); l != nil || err != nil {
			t.Errorf("%s: %v, %v", name, l, err)
		}
	}
}

func TestASocketSomewhereElseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.sock")
	_, err := listener("/run/other.sock", env(map[string]string{"LISTEN_PID": "42", "LISTEN_FDS": "1"}), 42, passed(t, path))
	if err == nil {
		t.Fatal("a socket that no client looks for was accepted")
	}
}

func TestMoreThanOneSocketIsRefused(t *testing.T) {
	if _, err := listener("/x", env(map[string]string{"LISTEN_PID": "42", "LISTEN_FDS": "2"}), 42, -1); err == nil {
		t.Fatal("two sockets were accepted")
	}
}
