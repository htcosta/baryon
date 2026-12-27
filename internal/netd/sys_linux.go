package netd

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/htcosta/baryon/internal/network"
)

// SysSystem is the real host: netlink, nftables and sockets, through the same code the daemon uses when it is root.
type SysSystem struct{ network.SysHost }

var _ System = SysSystem{}

func (SysSystem) ListenDHCP(iface string) (net.PacketConn, error) { return network.ListenDHCP(iface) }

func (SysSystem) ListenDNS(addr netip.Addr) (net.PacketConn, net.Listener, error) {
	return network.ListenDNS(addr)
}

func (SysSystem) SetTapOwner(name string, uid, gid uint32) error {
	return network.SetTapOwner(name, uid, gid)
}

// dhcpPort is the port a socket of ListenDHCP is bound to.
const dhcpPort = 67

// OwnsDHCP checks that f is a UDP socket on the DHCP port, bound to iface, in the helper's network namespace. Binding that port
// there takes a capability no user has, so whoever holds such a socket was given it by the helper.
func (SysSystem) OwnsDHCP(f *os.File, iface string) (owns bool) {
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	own, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(own)
	here, err := unix.GetsockoptUint64(own, unix.SOL_SOCKET, unix.SO_NETNS_COOKIE)
	if err != nil {
		return false
	}
	_ = rc.Control(func(fd uintptr) {
		s := int(fd)
		typ, err := unix.GetsockoptInt(s, unix.SOL_SOCKET, unix.SO_TYPE)
		if err != nil || typ != unix.SOCK_DGRAM {
			return
		}
		sa, err := unix.Getsockname(s)
		if in, ok := sa.(*unix.SockaddrInet4); err != nil || !ok || in.Port != dhcpPort {
			return
		}
		if dev, err := unix.GetsockoptString(s, unix.SOL_SOCKET, unix.SO_BINDTODEVICE); err != nil || dev != iface {
			return
		}
		there, err := unix.GetsockoptUint64(s, unix.SOL_SOCKET, unix.SO_NETNS_COOKIE)
		owns = err == nil && there == here
	})
	return owns
}

// sysNet is where the kernel lists the network devices.
var sysNet = "/sys/class/net"

func (SysSystem) TapInfo(name string) (exists, isTap bool, uid uint32) {
	dir := filepath.Join(sysNet, name)
	if _, err := os.Lstat(dir); err != nil {
		return false, false, 0
	}
	return true, isTapDir(dir), tapOwner(dir)
}

func isTapDir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "tun_flags"))
	return err == nil
}

// tapOwner is the owner of a tap, from sysfs; a tap with none (-1) is nobody's, which no uid is.
func tapOwner(dir string) uint32 {
	b, err := os.ReadFile(filepath.Join(dir, "owner"))
	if err != nil {
		return ^uint32(0)
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32)
	if err != nil {
		return ^uint32(0)
	}
	return uint32(n)
}

func (SysSystem) CountTaps(uid uint32) (int, error) {
	ents, err := os.ReadDir(sysNet)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "bn") {
			continue
		}
		dir := filepath.Join(sysNet, e.Name())
		if isTapDir(dir) && tapOwner(dir) == uid {
			n++
		}
	}
	return n, nil
}

func (SysSystem) CountLinks(bridges []string) (int, error) {
	n := 0
	for _, b := range bridges {
		ents, err := os.ReadDir(filepath.Join(sysNet, b, "brif"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return 0, err
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "bv") {
				n++
			}
		}
	}
	return n, nil
}

func (SysSystem) LinkExists(name string) bool {
	_, err := os.Lstat(filepath.Join(sysNet, name))
	return err == nil
}

// OpenNetns pins the network namespace of a process and finds out whose it is. The pid is looked at once: a pidfd says it is still the
// process it was when the namespace was opened (a pid that was freed and reused is not), and from then on only the descriptor of the
// namespace is used. Whose it is comes from the user namespace that owns it: the one a rootless Podman makes for its user, which is
// owned by that user; a container of root's is in the initial one.
func (SysSystem) OpenNetns(pid int) (*Netns, error) {
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("no such process: %w", err)
	}
	defer unix.Close(pidfd)
	f, err := os.Open(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return nil, err
	}
	// Had the process ended and the pid been reused between pidfd_open and the open, the signal that tests for it would have failed:
	// a pidfd is of the process it was made for. "Not permitted" is said of a process that is there (the helper's unit gives it no
	// CAP_KILL), "no such process" of one that is gone.
	if err := unix.PidfdSendSignal(pidfd, 0, nil, 0); err != nil && !errors.Is(err, unix.EPERM) {
		f.Close()
		return nil, fmt.Errorf("the process is gone: %w", err)
	}
	owner, err := namespaceOwner(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Netns{File: f, OwnerUID: owner}, nil
}

// namespaceOwner is the uid of whoever made the user namespace that owns the namespace of f; root (0) when it is the initial one.
func namespaceOwner(f *os.File) (uint32, error) {
	ufd, err := unix.IoctlRetInt(int(f.Fd()), unix.NS_GET_USERNS)
	if err != nil {
		return 0, fmt.Errorf("the user namespace that owns it: %w", err)
	}
	userns := os.NewFile(uintptr(ufd), "userns")
	defer userns.Close()
	var a, b syscall.Stat_t
	if err := syscall.Fstat(int(userns.Fd()), &a); err != nil {
		return 0, err
	}
	// The helper is root of the user namespace it runs in (the initial one of its host): a namespace owned by that one is root's.
	if err := syscall.Stat("/proc/self/ns/user", &b); err == nil && a.Dev == b.Dev && a.Ino == b.Ino {
		return 0, nil
	}
	owner, err := unix.IoctlGetInt(int(userns.Fd()), unix.NS_GET_OWNER_UID)
	if err != nil {
		return 0, fmt.Errorf("who owns the user namespace: %w", err)
	}
	return uint32(owner), nil
}
