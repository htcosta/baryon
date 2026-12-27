package netd

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/htcosta/baryon/internal/network"
)

// Client talks to the helper over one connection, which is also the lease on the networks it has opened: when the connection ends,
// the helper lets them go.
type Client struct {
	socket string
	uid    uint32

	mu     sync.Mutex
	conn   *net.UnixConn
	nets   []NetworkInfo
	opened map[string]*Opened
}

// Opened is a network taken from the helper: the sockets its DHCP and DNS are served on.
type Opened struct {
	DHCP   net.PacketConn
	DNSUDP net.PacketConn
	DNSTCP net.Listener
}

// Dial connects to the helper's socket and asks what the caller may use.
func Dial(socket string) (*Client, error) {
	// the effective uid is what SO_PEERCRED tells the helper, and what it names devices by
	c := &Client{socket: socket, uid: uint32(os.Geteuid()), opened: map[string]*Opened{}}
	if err := c.connect(); err != nil {
		return nil, err
	}
	if _, err := c.Networks(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) connect() error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: c.socket, Net: "unix"})
	if err != nil {
		return fmt.Errorf("the network helper at %s: %w", c.socket, err)
	}
	c.conn = conn
	return nil
}

// Close ends the connection; the helper lets go of the networks this client held. Sockets already handed over stay with their owners.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	return err
}

// call sends a request and reads its answer. A connection the helper has dropped (it was restarted) is made again once.
func (c *Client) call(req Request) (Response, []*os.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for attempt := 0; ; attempt++ {
		var resp Response
		var files []*os.File
		var err error
		if c.conn == nil {
			if err := c.connect(); err != nil {
				return Response{}, nil, err
			}
			err = c.takeAgain()
		}
		if err == nil {
			resp, files, err = c.exchange(req, nil)
		}
		if err != nil {
			c.conn.Close()
			c.conn = nil
			if attempt == 0 && (errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF) || isBrokenPipe(err)) {
				continue
			}
			return Response{}, nil, fmt.Errorf("the network helper: %w", err)
		}
		if !resp.OK {
			for _, f := range files {
				f.Close()
			}
			return resp, nil, &Error{Code: resp.Code, Msg: resp.Error}
		}
		return resp, files, nil
	}
}

// exchange sends one request on the connection, with descriptors if any, and reads the answer.
func (c *Client) exchange(req Request, fds []int) (resp Response, files []*os.File, err error) {
	c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	defer c.conn.SetDeadline(time.Time{})
	if err = writeFDs(c.conn, req, fds); err == nil {
		files, err = readMsg(c.conn, &resp, maxFDs)
	}
	return resp, files, err
}

// takeAgain holds, on a new connection, the networks this client serves: the lease ended with the old one, and without it the
// helper refuses taps and links. A refusal is left alone: the request that follows is then refused too.
func (c *Client) takeAgain() error {
	for name, o := range c.opened {
		sc, ok := o.DHCP.(syscall.Conn) // a bridged network has no socket, and needs no lease
		if !ok {
			continue
		}
		rc, err := sc.SyscallConn()
		if err != nil {
			continue
		}
		var files []*os.File
		cerr := rc.Control(func(fd uintptr) {
			_, files, err = c.exchange(Request{Op: OpOpen, Network: name, Lease: true}, []int{int(fd)})
		})
		for _, f := range files {
			f.Close()
		}
		if cerr == nil && err != nil { // cerr: the socket was closed, so the network is no longer served
			return err
		}
	}
	return nil
}

// Networks lists the networks the caller may use.
func (c *Client) Networks() ([]NetworkInfo, error) {
	resp, _, err := c.call(Request{Op: OpNetworks})
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.nets = resp.Networks
	c.mu.Unlock()
	return resp.Networks, nil
}

func (c *Client) network(name string) (NetworkInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.nets {
		if n.Name == name {
			return n, true
		}
	}
	return NetworkInfo{}, false
}

func (c *Client) byBridge(bridge string) (NetworkInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.nets {
		if n.Bridge == bridge {
			return n, true
		}
	}
	return NetworkInfo{}, false
}

// Open takes a network: the helper holds it for this connection and hands over the sockets for DHCP and DNS. A bridged network has none.
func (c *Client) Open(name string) (*Opened, error) {
	c.mu.Lock()
	if o, ok := c.opened[name]; ok {
		c.mu.Unlock()
		return o, nil
	}
	c.mu.Unlock()
	resp, files, err := c.call(Request{Op: OpOpen, Network: name})
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	o := &Opened{}
	if len(resp.FDs) != len(files) {
		return nil, fmt.Errorf("the network helper sent %d descriptors for %v", len(files), resp.FDs)
	}
	for i, kind := range resp.FDs {
		switch kind {
		case "dhcp":
			o.DHCP, err = net.FilePacketConn(files[i])
		case "dns-udp":
			o.DNSUDP, err = net.FilePacketConn(files[i])
		case "dns-tcp":
			o.DNSTCP, err = net.FileListener(files[i])
		default:
			err = fmt.Errorf("a descriptor named %q", kind)
		}
		if err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	c.opened[name] = o
	c.mu.Unlock()
	return o, nil
}

// Host is the network.Host that asks the helper for what needs privilege. Bridges and the NAT are the helper's own business, made from
// its policy when it started: here they are only checked to be what the daemon expects.
func (c *Client) Host() *HelperHost { return &HelperHost{c: c} }

// HelperHost implements network.Host (and network.TapNamer) over a Client.
type HelperHost struct{ c *Client }

var (
	_ network.Host     = (*HelperHost)(nil)
	_ network.TapNamer = (*HelperHost)(nil)
)

// ActualTap is the name of the tap the helper makes for a logical one.
func (h *HelperHost) ActualTap(logical string) string { return ActualTap(h.c.uid, logical) }

// EnsureBridge checks that the bridge is the helper's for a network that is up, with the address the daemon expects. It never made it.
func (h *HelperHost) EnsureBridge(name string, addr netip.Prefix) (bool, error) {
	n, ok := h.c.byBridge(name)
	if !ok {
		return false, fmt.Errorf("bridge %s is not one of the networks the helper lets you use", name)
	}
	if !n.Up {
		return false, fmt.Errorf("network %s is not up: %s", n.Name, n.Error)
	}
	if want, err := netip.ParseAddr(n.Gateway); err != nil || want != addr.Addr() {
		return false, fmt.Errorf("the gateway of %s is %s, not %s", n.Name, n.Gateway, addr.Addr())
	}
	return false, nil
}

func (h *HelperHost) CheckBridge(name string) error {
	n, ok := h.c.byBridge(name)
	switch {
	case !ok:
		return fmt.Errorf("bridge %s is not one of the networks the helper lets you use", name)
	case !n.Up:
		return fmt.Errorf("network %s is not up: %s", n.Name, n.Error)
	}
	return nil
}

// DeleteBridge does nothing: the helper's bridges are the administrator's, and stay.
func (h *HelperHost) DeleteBridge(string) error { return nil }

func (h *HelperHost) EnsureTap(logical, bridge string) error {
	n, ok := h.c.byBridge(bridge)
	if !ok {
		return fmt.Errorf("bridge %s is not one of the networks the helper lets you use", bridge)
	}
	if _, err := h.c.Open(n.Name); err != nil && n.Mode == "nat" { // the lease is the one the daemon took when it brought the network up
		return err
	}
	_, _, err := h.c.call(Request{Op: OpTap, Network: n.Name, Name: logical})
	return err
}

func (h *HelperHost) DeleteTap(logical string) error {
	_, _, err := h.c.call(Request{Op: OpUntap, Name: logical})
	return err
}

func (h *HelperHost) EnsureContainerLink(l network.ContainerLink) error {
	n, ok := h.c.byBridge(l.Bridge)
	if !ok {
		return fmt.Errorf("bridge %s is not one of the networks the helper lets you use", l.Bridge)
	}
	_, _, err := h.c.call(Request{
		Op: OpLink, Network: n.Name, Name: l.HostIf, PID: l.PID, IfName: l.IfName, MAC: l.MAC, Addr: l.Addr.String(), Gateway: l.Gateway.String(),
	})
	return err
}

// SetNAT does nothing: the helper makes the rules of its networks from its policy, and the daemon cannot ask for others.
func (h *HelperHost) SetNAT([]network.NATRule) error { return nil }

// ListenDHCP is network.Config.ListenDHCP: the socket the helper opened for the network of that bridge.
func (h *HelperHost) ListenDHCP(bridge string) (net.PacketConn, error) {
	n, ok := h.c.byBridge(bridge)
	if !ok {
		return nil, fmt.Errorf("bridge %s is not one of the networks the helper lets you use", bridge)
	}
	o, err := h.c.Open(n.Name)
	if err != nil {
		return nil, err
	}
	if o.DHCP == nil {
		return nil, fmt.Errorf("the helper sent no DHCP socket for %s", n.Name)
	}
	return o.DHCP, nil
}

// ListenDNS is network.Config.ListenDNS, for the network whose gateway is addr.
func (h *HelperHost) ListenDNS(addr netip.Addr) (net.PacketConn, net.Listener, error) {
	h.c.mu.Lock()
	var name string
	for _, n := range h.c.nets {
		if n.Gateway == addr.String() {
			name = n.Name
		}
	}
	h.c.mu.Unlock()
	if name == "" {
		return nil, nil, fmt.Errorf("no network of the helper has the gateway %s", addr)
	}
	o, err := h.c.Open(name)
	if err != nil {
		return nil, nil, err
	}
	if o.DNSUDP == nil || o.DNSTCP == nil {
		return nil, nil, fmt.Errorf("the helper sent no DNS sockets for %s", name)
	}
	return o.DNSUDP, o.DNSTCP, nil
}

func isBrokenPipe(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && (errors.Is(op.Err, syscall.EPIPE) || errors.Is(op.Err, syscall.ECONNRESET))
}
