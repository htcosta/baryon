package netd

import (
	"fmt"
	"net"
	"syscall"
)

// peerCred reads SO_PEERCRED: who made the connection, as the kernel says.
func peerCred(c *net.UnixConn) (Cred, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return Cred{}, err
	}
	var u *syscall.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) { u, serr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED) }); err != nil {
		return Cred{}, err
	}
	if serr != nil {
		return Cred{}, fmt.Errorf("SO_PEERCRED: %w", serr)
	}
	return Cred{UID: u.Uid, GID: u.Gid, PID: u.Pid}, nil
}
