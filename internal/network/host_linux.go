package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// natTable is the nftables table baryon owns; nothing else is ever touched.
const natTable = "baryon"

// SysHost configures the real host through netlink and nftables.
type SysHost struct{}

var _ Host = SysHost{}

func (SysHost) EnsureBridge(name string, addr netip.Prefix) (bool, error) {
	created := false
	link, err := netlink.LinkByName(name)
	var notFound netlink.LinkNotFoundError
	switch {
	case errors.As(err, &notFound):
		if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
			return false, fmt.Errorf("create bridge %s: %w", name, err)
		}
		created = true
		if link, err = netlink.LinkByName(name); err != nil {
			return created, err
		}
	case err != nil:
		return false, fmt.Errorf("look up %s: %w", name, err)
	}
	if _, ok := link.(*netlink.Bridge); !ok {
		return false, fmt.Errorf("%s exists but is a %s, not a bridge", name, link.Type())
	}

	want := &netlink.Addr{IPNet: &net.IPNet{IP: addr.Addr().AsSlice(), Mask: net.CIDRMask(addr.Bits(), 32)}}
	have, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return created, err
	}
	present := false
	for _, a := range have {
		present = present || a.Equal(*want)
	}
	if !present {
		if err := netlink.AddrAdd(link, want); err != nil {
			return created, fmt.Errorf("add %s to %s: %w", addr, name, err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return created, fmt.Errorf("bring %s up: %w", name, err)
	}
	return created, nil
}

func (SysHost) CheckBridge(name string) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("bridge %s: %w", name, err)
	}
	if _, ok := link.(*netlink.Bridge); !ok {
		return fmt.Errorf("%s is a %s, not a bridge", name, link.Type())
	}
	return nil
}

func (SysHost) DeleteBridge(name string) error { return deleteLink(name) }

func (SysHost) EnsureTap(name, bridge string) error {
	br, err := netlink.LinkByName(bridge)
	if err != nil {
		return fmt.Errorf("bridge %s: %w", bridge, err)
	}
	link, err := netlink.LinkByName(name)
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) {
		// Persistent, so it outlives this file descriptor and QEMU can open it by name.
		tap := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: name}, Mode: netlink.TUNTAP_MODE_TAP, Flags: netlink.TUNTAP_NO_PI}
		if err := netlink.LinkAdd(tap); err != nil {
			return fmt.Errorf("create tap %s: %w", name, err)
		}
		link, err = netlink.LinkByName(name)
	}
	if err != nil {
		return err
	}
	if err := netlink.LinkSetMaster(link, br); err != nil {
		return fmt.Errorf("attach %s to %s: %w", name, bridge, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring %s up: %w", name, err)
	}
	return nil
}

// EnsureContainerLink needs CAP_NET_ADMIN and CAP_SYS_ADMIN (entering another network namespace), which the daemon
// has when it runs as root. The container's side is configured through a netlink handle opened inside its
// namespace, so no thread of the daemon ever switches namespace.
func (SysHost) EnsureContainerLink(l ContainerLink) (err error) {
	br, err := netlink.LinkByName(l.Bridge)
	if err != nil {
		return fmt.Errorf("bridge %s: %w", l.Bridge, err)
	}
	if host, err := netlink.LinkByName(l.HostIf); err == nil {
		// The pair exists (the daemon restarted): only the bridge side may have been lost.
		if err := netlink.LinkSetMaster(host, br); err != nil {
			return fmt.Errorf("attach %s to %s: %w", l.HostIf, l.Bridge, err)
		}
		return netlink.LinkSetUp(host)
	}
	mac, err := net.ParseMAC(l.MAC)
	if err != nil {
		return fmt.Errorf("mac %q: %w", l.MAC, err)
	}
	var ns netns.NsHandle
	if l.NetnsFd > 0 {
		ns = netns.NsHandle(l.NetnsFd) // the caller's, and the caller closes it
	} else {
		if ns, err = netns.GetFromPath(fmt.Sprintf("/proc/%d/ns/net", l.PID)); err != nil {
			return fmt.Errorf("open the network namespace of process %d: %w", l.PID, err)
		}
		defer ns.Close()
	}

	peer := "bp" + l.HostIf[2:] // a temporary name in the host's namespace: the final one may already be taken here
	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: l.HostIf}, PeerName: peer, PeerHardwareAddr: mac}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("create the veth pair %s: %w", l.HostIf, err)
	}
	defer func() {
		if err != nil { // deleting one end deletes both
			_ = netlink.LinkDel(veth)
		}
	}()
	host, err := netlink.LinkByName(l.HostIf)
	if err != nil {
		return err
	}
	pl, err := netlink.LinkByName(peer)
	if err != nil {
		return err
	}
	if err := netlink.LinkSetNsFd(pl, int(ns)); err != nil {
		return fmt.Errorf("move %s into the container: %w", peer, err)
	}
	if err := netlink.LinkSetMaster(host, br); err != nil {
		return fmt.Errorf("attach %s to %s: %w", l.HostIf, l.Bridge, err)
	}
	if err := netlink.LinkSetUp(host); err != nil {
		return fmt.Errorf("bring %s up: %w", l.HostIf, err)
	}

	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		return fmt.Errorf("open netlink in the container: %w", err)
	}
	defer h.Close()
	in, err := h.LinkByName(peer)
	if err != nil {
		return err
	}
	if err := h.LinkSetName(in, l.IfName); err != nil {
		return fmt.Errorf("name the container's interface %s: %w", l.IfName, err)
	}
	if in, err = h.LinkByName(l.IfName); err != nil {
		return err
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: l.Addr.Addr().AsSlice(), Mask: net.CIDRMask(l.Addr.Bits(), 32)}}
	if err := h.AddrAdd(in, addr); err != nil {
		return fmt.Errorf("give the container %s: %w", l.Addr, err)
	}
	if err := h.LinkSetUp(in); err != nil {
		return fmt.Errorf("bring the container's %s up: %w", l.IfName, err)
	}
	if lo, err := h.LinkByName("lo"); err == nil {
		_ = h.LinkSetUp(lo) // best effort: Podman normally has it up already
	}
	route := &netlink.Route{LinkIndex: in.Attrs().Index, Gw: l.Gateway.AsSlice(), Scope: netlink.SCOPE_UNIVERSE}
	if err := h.RouteAdd(route); err != nil {
		return fmt.Errorf("add the default route via %s: %w", l.Gateway, err)
	}
	return nil
}

func (SysHost) DeleteTap(name string) error { return deleteLink(name) }

func deleteLink(name string) error {
	link, err := netlink.LinkByName(name)
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return netlink.LinkDel(link)
}

func (SysHost) SetNAT(rules []NATRule) error {
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables: %w", err)
	}
	defer func() { _ = c.CloseLasting() }()
	table := &nftables.Table{Name: natTable, Family: nftables.TableFamilyIPv4}

	if len(rules) == 0 {
		if _, err := c.ListTableOfFamily(natTable, nftables.TableFamilyIPv4); err != nil {
			return nil // nothing there to remove
		}
		c.DelTable(table)
		return c.Flush()
	}

	// One transaction: the table is emptied and refilled atomically, so traffic never sees a
	// half-built ruleset and a restart cannot leave rules of a network that was removed.
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o644); err != nil {
		return fmt.Errorf("enable ipv4 forwarding: %w", err)
	}
	c.AddTable(table)
	c.FlushTable(table)
	post := c.AddChain(&nftables.Chain{
		Name: "postrouting", Table: table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
	})
	for _, r := range rules {
		c.AddRule(&nftables.Rule{Table: table, Chain: post, Exprs: masqueradeExprs(r)})
	}
	// Isolation is made of drops, which are final wherever they are: a firewall that trusts the bridge (firewalld's
	// trusted zone, ufw's allow) cannot undo them, and they come before the others'.
	if in, fwd := isolationRules(rules); len(in)+len(fwd) > 0 {
		first := nftables.ChainPriorityRef(-10)
		input := c.AddChain(&nftables.Chain{Name: "input", Table: table, Type: nftables.ChainTypeFilter, Hooknum: nftables.ChainHookInput, Priority: first})
		forward := c.AddChain(&nftables.Chain{Name: "forward", Table: table, Type: nftables.ChainTypeFilter, Hooknum: nftables.ChainHookForward, Priority: first})
		for _, e := range in {
			c.AddRule(&nftables.Rule{Table: table, Chain: input, Exprs: e})
		}
		for _, e := range fwd {
			c.AddRule(&nftables.Rule{Table: table, Chain: forward, Exprs: e})
		}
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("install nat rules: %w", err)
	}
	return nil
}

// masqueradeExprs is `ip saddr <subnet> oifname != "<bridge>" masquerade`.
func masqueradeExprs(r NATRule) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4}, // ip saddr
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: maskBytes(r.Subnet), Xor: []byte{0, 0, 0, 0}},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: r.Subnet.Addr().AsSlice()},
		&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ifnameBytes(r.Bridge)},
		&expr.Masq{},
	}
}

// maskBytes is the netmask of prefix as four bytes.
func maskBytes(prefix netip.Prefix) []byte { return net.CIDRMask(prefix.Bits(), 32) }

// ifnameBytes is an interface name as nftables compares it: NUL terminated.
func ifnameBytes(name string) []byte { return append([]byte(name), 0) }

// isolationRules are the rules of the input chain (what reaches the host) and of the forward chain (what crosses
// bridges) that keep the guests of the isolated networks in their place. Per isolated bridge B, in the input chain:
// replies to what the host started, DHCP, DNS and ping are accepted, everything else coming in from B is dropped (that
// includes the host's other addresses: it is the host that is being protected, not one address). In the forward chain
// whatever goes between B and any other baryon bridge, either way, is dropped; forwarding to the internet is not touched.
func isolationRules(rules []NATRule) (input, forward [][]expr.Any) {
	seen := map[[2]string]bool{}
	for _, r := range rules {
		if !r.Isolated {
			continue
		}
		from := fromBridge(r.Bridge)
		input = append(input,
			concat(from, ctRepliesTo(), verdict(expr.VerdictAccept)),
			concat(from, l4(unix.IPPROTO_UDP), dport(67), verdict(expr.VerdictAccept)),
			concat(from, l4(unix.IPPROTO_UDP), dport(53), verdict(expr.VerdictAccept)),
			concat(from, l4(unix.IPPROTO_TCP), dport(53), verdict(expr.VerdictAccept)),
			concat(from, l4(unix.IPPROTO_ICMP), verdict(expr.VerdictAccept)),
			concat(from, verdict(expr.VerdictDrop)),
		)
		for _, o := range rules {
			if o.Bridge == r.Bridge {
				continue
			}
			for _, pair := range [][2]string{{r.Bridge, o.Bridge}, {o.Bridge, r.Bridge}} {
				if seen[pair] {
					continue
				}
				seen[pair] = true
				forward = append(forward, concat(fromBridge(pair[0]), toBridge(pair[1]), verdict(expr.VerdictDrop)))
			}
		}
	}
	return input, forward
}

func concat(parts ...[]expr.Any) []expr.Any {
	var out []expr.Any
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func fromBridge(name string) []expr.Any {
	return []expr.Any{&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifnameBytes(name)}}
}

func toBridge(name string) []expr.Any {
	return []expr.Any{&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifnameBytes(name)}}
}

// ctRepliesTo is `ct state established,related`.
func ctRepliesTo() []expr.Any {
	bits := binaryutil.NativeEndian.PutUint32(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED)
	return []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: bits, Xor: binaryutil.NativeEndian.PutUint32(0)},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(0)},
	}
}

// l4 is `meta l4proto <proto>`.
func l4(proto byte) []expr.Any {
	return []expr.Any{&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1}, &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}}}
}

// dport is the destination port of a tcp or udp packet (after l4 has said which).
func dport(port uint16) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
	}
}

func verdict(k expr.VerdictKind) []expr.Any { return []expr.Any{&expr.Verdict{Kind: k}} }
