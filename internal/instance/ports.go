package instance

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// DefaultPortHost is where a published port listens when the mapping names no address: the host's own
// loopback. Making a service reachable from the network is a decision to write down (0.0.0.0:8080:80).
const DefaultPortHost = "127.0.0.1"

// PortMap publishes one port of an instance on the host: connections to HostIP:HostPort reach GuestPort.
type PortMap struct {
	HostIP    string // an IPv4 address; 0.0.0.0 is every address of the host
	HostPort  uint16
	GuestPort uint16
	Proto     string // "tcp" or "udp"
}

// String is the form ParsePort reads.
func (p PortMap) String() string {
	return fmt.Sprintf("%s:%d:%d/%s", p.HostIP, p.HostPort, p.GuestPort, p.Proto)
}

// ParsePort reads [HOSTIP:]HOSTPORT:GUESTPORT[/tcp|/udp], e.g. "8080:80", "0.0.0.0:2222:22" or "5353:53/udp".
// TCP is the default. HOSTIP is an IPv4 address and defaults to DefaultPortHost.
func ParsePort(s string) (PortMap, error) {
	bad := func(why string) (PortMap, error) {
		return PortMap{}, fmt.Errorf("port %q: %s (use [HOSTIP:]HOSTPORT:GUESTPORT[/tcp|udp])", s, why)
	}
	spec, proto, hasProto := strings.Cut(s, "/")
	p := PortMap{HostIP: DefaultPortHost, Proto: "tcp"}
	if hasProto {
		if proto != "tcp" && proto != "udp" {
			return bad("the protocol must be tcp or udp")
		}
		p.Proto = proto
	}
	parts := strings.Split(spec, ":")
	if len(parts) == 3 {
		a, err := netip.ParseAddr(parts[0])
		if err != nil || !a.Is4() {
			return bad("the host address must be an IPv4 address")
		}
		p.HostIP, parts = a.String(), parts[1:]
	}
	if len(parts) != 2 {
		return bad("expected a host port and a guest port")
	}
	port := func(v string) (uint16, bool) {
		n, err := strconv.ParseUint(v, 10, 16)
		return uint16(n), err == nil && n >= 1
	}
	var ok1, ok2 bool
	if p.HostPort, ok1 = port(parts[0]); !ok1 {
		return bad("the host port must be between 1 and 65535")
	}
	if p.GuestPort, ok2 = port(parts[1]); !ok2 {
		return bad("the guest port must be between 1 and 65535")
	}
	return p, nil
}

// PortMaps returns the parsed Ports. Validate has checked them, so an entry that does not parse is skipped.
func (s Spec) PortMaps() []PortMap {
	out := make([]PortMap, 0, len(s.Ports))
	for _, v := range s.Ports {
		if p, err := ParsePort(v); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// validatePorts checks every mapping and that no two take the same host port.
func validatePorts(ports []string) []error {
	var errs []error
	seen := map[string]string{}
	for _, v := range ports {
		p, err := ParsePort(v)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		key := fmt.Sprintf("%s/%d/%s", p.HostIP, p.HostPort, p.Proto)
		wild := fmt.Sprintf("0.0.0.0/%d/%s", p.HostPort, p.Proto)
		if prev, dup := seen[key]; dup {
			errs = append(errs, fmt.Errorf("port %q: host port %d/%s is already published by %q", v, p.HostPort, p.Proto, prev))
		} else if prev, dup := seen[wild]; dup && p.HostIP != "0.0.0.0" {
			errs = append(errs, fmt.Errorf("port %q: host port %d/%s is already published on every address by %q", v, p.HostPort, p.Proto, prev))
		}
		seen[key] = v
	}
	return errs
}
