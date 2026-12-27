package network

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
)

// Host is the privileged part of networking: bridges, tap devices and NAT rules on the host.
// The real implementation (SysHost) needs CAP_NET_ADMIN; tests use a fake.
type Host interface {
	// EnsureBridge makes sure bridge name exists, is up and has addr (the gateway with its prefix
	// length). It reports whether it had to create the bridge.
	EnsureBridge(name string, addr netip.Prefix) (created bool, err error)
	// CheckBridge verifies that an existing bridge (bridged networks, made by the admin) is usable.
	CheckBridge(name string) error
	// DeleteBridge removes a bridge.
	DeleteBridge(name string) error
	// EnsureTap creates tap device name attached to bridge, up and ready for QEMU to open.
	EnsureTap(name, bridge string) error
	// DeleteTap removes a tap device; one that does not exist is not an error.
	DeleteTap(name string) error
	// EnsureContainerLink connects the network namespace of a running container to a bridge. Called again for
	// a link that exists (after a daemon restart, which may have made the bridge anew) it only reconnects it.
	EnsureContainerLink(l ContainerLink) error
	// SetNAT makes exactly these networks masqueraded and enables IPv4 forwarding. No rules
	// removes baryon's NAT table.
	SetNAT(rules []NATRule) error
}

// ContainerLink describes the veth pair that joins a container to a bridge: one end on the bridge, the
// other inside the container's network namespace, configured there.
type ContainerLink struct {
	HostIf string // name of the end on the host, which is enslaved to Bridge; removed with the container's namespace
	Bridge string
	PID    int // a process of the container: its network namespace is /proc/PID/ns/net
	// NetnsFd is a descriptor of that namespace, already opened (and, for a helper acting for somebody else, checked): when it is not
	// zero it is used and PID is not looked at again. The caller keeps ownership of it.
	NetnsFd int
	IfName  string // name of the interface inside the container, e.g. eth0
	MAC     string
	Addr    netip.Prefix // the container's address with the network's prefix length
	Gateway netip.Addr   // default route inside the container
}

// NATRule masquerades the traffic a subnet sends out through any interface except its own bridge.
type NATRule struct {
	Subnet   netip.Prefix
	Bridge   string
	Isolated bool // also drop what its guests send to the host (except DHCP, DNS, ping) and to other baryon bridges
}

// TapNamer is implemented by a Host whose real device names are not the ones baryon asks for: the helper of docs/user-mode.md names the
// devices of each user itself, so that one user cannot take the names of another. Networks asks for the name QEMU is to open.
type TapNamer interface {
	// ActualTap is the name of the device that EnsureTap makes for the logical name.
	ActualTap(logical string) string
}

// TapName returns the host interface name of an instance's NIC. Interface names are limited to
// 15 characters while instance names can be longer, so the name is a short hash; it is stable,
// so a restarted daemon finds the tap of a running instance.
func TapName(network, instance string) string {
	sum := sha256.Sum256([]byte(network + "/" + instance))
	return "bn" + hex.EncodeToString(sum[:])[:10]
}
