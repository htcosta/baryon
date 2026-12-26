package api

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/user"
	"slices"
	"strconv"
	"syscall"
)

// Cred identifies the process on the other end of the unix socket, as the kernel sees it.
type Cred struct {
	UID, GID uint32
	PID      int32
}

func (c Cred) String() string { return fmt.Sprintf("uid=%d gid=%d pid=%d", c.UID, c.GID, c.PID) }

type credKey struct{}

// peerCred reads SO_PEERCRED from a unix socket connection.
func peerCred(c net.Conn) (Cred, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return Cred{}, fmt.Errorf("not a unix connection (%T)", c)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Cred{}, err
	}
	var ucred *syscall.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		ucred, serr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return Cred{}, err
	}
	if serr != nil {
		return Cred{}, serr
	}
	return Cred{UID: ucred.Uid, GID: ucred.Gid, PID: ucred.Pid}, nil
}

func withCred(ctx context.Context, c Cred) context.Context {
	return context.WithValue(ctx, credKey{}, c)
}

func credFrom(ctx context.Context) (Cred, bool) {
	c, ok := ctx.Value(credKey{}).(Cred)
	return c, ok
}

// Authorizer decides whether a peer may use the API.
type Authorizer func(Cred) error

// GroupAuthorizer allows root, the user the daemon itself runs as, and members of group
// (primary or supplementary). The socket's file mode already keeps others out; this checks
// the identity of whoever actually connected.
func GroupAuthorizer(group string) Authorizer {
	self := uint32(os.Getuid())
	var gid string
	if g, err := user.LookupGroup(group); err == nil {
		gid = g.Gid
	}
	return func(c Cred) error {
		if c.UID == 0 || c.UID == self {
			return nil
		}
		if gid != "" {
			if n, err := strconv.ParseUint(gid, 10, 32); err == nil && c.GID == uint32(n) {
				return nil
			}
			if u, err := user.LookupId(strconv.FormatUint(uint64(c.UID), 10)); err == nil {
				if gids, err := u.GroupIds(); err == nil && slices.Contains(gids, gid) {
					return nil
				}
			}
		}
		return fmt.Errorf("uid %d is not root and not a member of group %q", c.UID, group)
	}
}
