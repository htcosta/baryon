package network

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// SetTapOwner makes a tap device (one that exists and persists, as EnsureTap leaves it) belong to a user and group, so that a QEMU
// running as that user may open it without any privilege. The daemon is root; QEMU of a VM with a window is not.
func SetTapOwner(name string, uid, gid uint32) error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/net/tun: %w", err)
	}
	defer unix.Close(fd)
	req, err := unix.NewIfreq(name)
	if err != nil {
		return fmt.Errorf("tap name %q: %w", name, err)
	}
	req.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, req); err != nil {
		return fmt.Errorf("attach to the tap %s: %w", name, err)
	}
	if err := unix.IoctlSetInt(fd, unix.TUNSETOWNER, int(uid)); err != nil {
		return fmt.Errorf("set the owner of %s: %w", name, err)
	}
	if err := unix.IoctlSetInt(fd, unix.TUNSETGROUP, int(gid)); err != nil {
		return fmt.Errorf("set the group of %s: %w", name, err)
	}
	return nil
}
