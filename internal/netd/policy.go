// Package netd is the helper of docs/user-mode.md: a small process that runs as root and does, for the users a root-owned file names,
// the few things of baryon's network that need privilege. What it will do is a fixed list of requests (proto.go); there is no request
// that takes a firewall rule, an interface name to make, a path or a subnet from the caller.
package netd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/config"
)

// DefaultPolicyPath is the file that says which user may use which network.
const DefaultPolicyPath = "/etc/baryon/networks.yaml"

// DefaultSocket is where the helper listens.
const DefaultSocket = "/run/baryon/netd.sock"

// PolicyNetwork is one network the helper makes and lets users join.
type PolicyNetwork struct {
	Mode     string   `yaml:"mode"`             // nat, or bridged for a bridge the administrator made
	Bridge   string   `yaml:"bridge"`           // its name
	Subnet   string   `yaml:"subnet,omitempty"` // nat only; the gateway is its first host address
	Isolated bool     `yaml:"isolated,omitempty"`
	Users    []string `yaml:"users"` // who may use it: a name, a uid, or @group
}

// Limits bound what one user can make.
type Limits struct {
	TapsPerUser  int `yaml:"taps_per_user"`
	LinksPerUser int `yaml:"links_per_user"`
}

// Policy is /etc/baryon/networks.yaml.
type Policy struct {
	Firewall string                   `yaml:"firewall"` // auto (open DHCP, DNS and ping of the bridges in the quarkos firewall) or off
	Networks map[string]PolicyNetwork `yaml:"networks"`
	Limits   Limits                   `yaml:"limits"`
}

var (
	userNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	numberRe   = regexp.MustCompile(`^[0-9]{1,10}$`)
)

// LoadPolicy reads the policy file. It refuses one that somebody other than root could have written, or that sits in a directory they
// could change: the file decides what root does for whom.
func LoadPolicy(file string) (*Policy, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	defer f.Close()
	if err := rootOnly(f, file); err != nil {
		return nil, err
	}
	dir, err := os.Open(filepath.Dir(file))
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	defer dir.Close()
	if err := rootOnly(dir, filepath.Dir(file)); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	return ParsePolicy(data)
}

func rootOnly(f *os.File, name string) error {
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 {
		return fmt.Errorf("policy: %s must be owned by root", name)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("policy: %s must not be writable by its group or by others (mode %v)", name, fi.Mode().Perm())
	}
	return nil
}

// ParsePolicy decodes and checks policy text; a key that is not known is an error.
func ParsePolicy(data []byte) (*Policy, error) {
	p := &Policy{Firewall: "auto", Limits: Limits{TapsPerUser: 32, LinksPerUser: 64}}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(p); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("policy: %w", err)
	}
	return p, p.validate()
}

func (p *Policy) validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf("policy: "+format, a...)) }
	if p.Firewall != "auto" && p.Firewall != "off" {
		add("firewall must be auto or off, got %q", p.Firewall)
	}
	if p.Limits.TapsPerUser < 1 || p.Limits.LinksPerUser < 1 {
		add("limits must be at least 1")
	}
	nets := map[string]config.Network{}
	bridges := map[string]string{}
	var prefixes []netip.Prefix
	var names []string
	for name := range p.Networks {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		n := p.Networks[name]
		nets[name] = config.Network{Mode: n.Mode, Subnet: n.Subnet, Bridge: n.Bridge, Isolated: n.Isolated}
		if other, dup := bridges[n.Bridge]; dup {
			add("networks %s and %s use the same bridge %s", other, name, n.Bridge)
		}
		bridges[n.Bridge] = name
		if len(n.Users) == 0 {
			add("networks.%s: users is empty: nobody could use it", name)
		}
		for _, u := range n.Users {
			if !validUser(u) {
				add("networks.%s: %q is not a user name, a uid, or @group", name, u)
			}
		}
		if pre, err := netip.ParsePrefix(n.Subnet); err == nil && n.Mode == config.ModeNAT {
			for _, o := range prefixes {
				if o.Overlaps(pre) {
					add("networks.%s: subnet %s overlaps %s", name, pre, o)
				}
			}
			prefixes = append(prefixes, pre)
		}
	}
	if err := config.ValidateNetworks(nets); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func validUser(u string) bool {
	if g, ok := cutGroup(u); ok {
		return userNameRe.MatchString(g)
	}
	return userNameRe.MatchString(u) || numberRe.MatchString(u)
}

func cutGroup(u string) (string, bool) {
	if len(u) > 1 && u[0] == '@' {
		return u[1:], true
	}
	return "", false
}

// Accounts is what the helper knows about the users of the host.
type Accounts interface {
	UID(name string) (uint32, bool)
	GID(group string) (uint32, bool)
	// GroupIDs are the groups the user is in, besides primaryGID.
	GroupIDs(uid uint32) []uint32
}

// SysAccounts reads the host's own user and group database.
type SysAccounts struct{}

func (SysAccounts) UID(name string) (uint32, bool) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(u.Uid, 10, 32)
	return uint32(n), err == nil
}

func (SysAccounts) GID(group string) (uint32, bool) {
	g, err := user.LookupGroup(group)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(g.Gid, 10, 32)
	return uint32(n), err == nil
}

func (SysAccounts) GroupIDs(uid uint32) []uint32 {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return nil
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil
	}
	var out []uint32
	for _, s := range ids {
		if n, err := strconv.ParseUint(s, 10, 32); err == nil {
			out = append(out, uint32(n))
		}
	}
	return out
}

// Allowed reports whether the caller may use the network. Root may use any of them: it could do everything the helper does without it.
func (p *Policy) Allowed(network string, c Cred, a Accounts) bool {
	n, ok := p.Networks[network]
	if !ok {
		return false
	}
	if c.UID == 0 {
		return true
	}
	for _, u := range n.Users {
		if g, isGroup := cutGroup(u); isGroup {
			gid, ok := a.GID(g)
			if ok && (c.GID == gid || slices.Contains(a.GroupIDs(c.UID), gid)) {
				return true
			}
			continue
		}
		if numberRe.MatchString(u) {
			if n, err := strconv.ParseUint(u, 10, 32); err == nil && uint32(n) == c.UID {
				return true
			}
			continue
		}
		if uid, ok := a.UID(u); ok && uid == c.UID {
			return true
		}
	}
	return false
}

// Gateway is the first host address of a nat network, which is what the daemon's own address pool makes the gateway.
func (n PolicyNetwork) Gateway() netip.Addr {
	if pre, err := netip.ParsePrefix(n.Subnet); err == nil {
		return pre.Masked().Addr().Next()
	}
	return netip.Addr{}
}
