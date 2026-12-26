package agent

import (
	"context"
	"net"

	"github.com/mdlayher/vsock"
)

// Listen listens for the host on the agent's vsock port. It runs inside a guest.
func Listen() (net.Listener, error) {
	return vsock.Listen(Port, nil)
}

// FromHostPeer reports whether a connection comes from the host. Guests are not reachable from
// each other over vsock, so this holds for every connection the hypervisor lets through; it is
// checked anyway, as the agent runs as root.
func FromHostPeer(a net.Addr) bool {
	va, ok := a.(*vsock.Addr)
	return ok && va.ContextID == vsock.Host
}

// Dial connects to the agent of the guest with the given vsock context id. It runs on the host.
func Dial(ctx context.Context, cid uint32) (net.Conn, error) {
	c, err := vsock.DialContext(ctx, cid, Port, nil)
	if err != nil {
		return nil, err
	}
	return c, nil
}
