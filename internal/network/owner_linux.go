package network

import (
	"fmt"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// SetTapOwner makes a tap device (one that exists and persists, as EnsureTap leaves it) belong to a user and group, so that a QEMU
// running as that user may open it without any privilege. The daemon is root; QEMU of a VM with a window is not.
func SetTapOwner(name string, uid, gid uint32) error {
	// TUNSETIFF makes a device of that name when there is none (one that vanishes when the descriptor closes), which would
	// look like success: so the tap has to be there already, and be a tap.
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("the tap %s: %w", name, err)
	}
	if _, ok := link.(*netlink.Tuntap); !ok {
		return fmt.Errorf("%s is a %s, not a tap", name, link.Type())
	}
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
