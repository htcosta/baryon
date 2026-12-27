// Package activation takes the listening socket systemd hands to a service started from a .socket unit (sd_listen_fds(3)).
package activation

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
)

// firstFD is the descriptor systemd passes the first socket on.
const firstFD = 3

// Listener is the unix socket systemd passed to this process, or nil when it passed none. path is where the program would have
// listened by itself: a unit that listens elsewhere is an error, because the clients look there. The listener does not remove
// the socket when it is closed: it is the .socket unit's, which starts the service again on the next connection.
//
// The variables that announced the socket are unset, and the socket is close-on-exec, so that no program started later (QEMU)
// takes it for its own.
func Listener(path string) (*net.UnixListener, error) {
	return listener(path, os.Getenv, os.Getpid(), firstFD)
}

func listener(path string, getenv func(string) string, pid, fd int) (*net.UnixListener, error) {
	if getenv("LISTEN_PID") != strconv.Itoa(pid) {
		return nil, nil // not started by a socket, or the variables are a parent's
	}
	n := getenv("LISTEN_FDS")
	for _, v := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		_ = os.Unsetenv(v)
	}
	if n != "1" {
		return nil, fmt.Errorf("socket activation: want one socket, systemd passed %q", n)
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "systemd socket")
	defer f.Close() // FileListener keeps a copy
	l, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("socket activation: %w", err)
	}
	u, ok := l.(*net.UnixListener)
	if !ok {
		l.Close()
		return nil, fmt.Errorf("socket activation: want a unix stream socket, got %s", l.Addr().Network())
	}
	if got := u.Addr().String(); got != path {
		u.Close()
		return nil, fmt.Errorf("socket activation: the .socket unit listens on %s, but the configured socket is %s", got, path)
	}
	return u, nil
}
