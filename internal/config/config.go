// Package config loads and validates the baryon daemon configuration.
package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

//go:embed default.yaml
var defaultYAML []byte

// DefaultYAML returns the shipped default configuration file.
func DefaultYAML() []byte { return bytes.Clone(defaultYAML) }

// Config is the root of the daemon configuration file.
type Config struct {
	Daemon   Daemon             `yaml:"daemon"`
	Storage  Storage            `yaml:"storage"`
	QEMU     QEMU               `yaml:"qemu"`
	Podman   Podman             `yaml:"podman"`
	Networks map[string]Network `yaml:"networks"`
	Images   Images             `yaml:"images"`
	// Firewall says whether the daemon opens the quarkos firewall for the DHCP, DNS and ping of its networks' guests:
	// "auto" (the default) does, "off" leaves that to the administrator.
	Firewall string `yaml:"firewall"`

	userMode bool // loaded for a daemon that is not root: networks come from the helper
}

// Podman says where Podman's API is. baryon runs containers on Podman and on nothing else.
type Podman struct {
	// Socket is Podman's API socket, unix:///absolute/path. Empty: /run/podman/podman.sock for root, the user's own
	// ($XDG_RUNTIME_DIR/podman/podman.sock, rootless Podman) for anybody else.
	Socket string `yaml:"socket"`
}

// Daemon configures the API socket.
type Daemon struct {
	Socket string `yaml:"socket"`
	// Group may use the daemon, and the socket is mode 0660 with it. Empty: the socket is mode 0600, for its owner alone, which is
	// what a daemon run by a user (not root) has.
	Group string `yaml:"group"`
	// Helper is the socket of the network helper (bn netd), which a daemon that is not root asks for its networks, taps and container
	// links (docs/user-mode.md). Where there is none, a user's daemon has the user network only. Not used by a daemon that is root.
	Helper string `yaml:"helper"`
	// KeepInstances leaves running VMs running when the daemon exits, for the next daemon to take over,
	// instead of shutting them down. The daemon must then not be what stops them: under systemd that means
	// KillMode=process.
	KeepInstances bool `yaml:"keep_instances"`
	// StopTimeout is how long a guest or container gets to shut itself down when it is stopped, by `bn stop` or
	// because the daemon (and so the host) is going down, before it is killed. At most MaxStopTimeout: a workstation
	// that is shutting down does not wait longer for any one guest.
	StopTimeout time.Duration `yaml:"stop_timeout"`
}

// MaxStopTimeout is the longest daemon.stop_timeout may be, and MinStopTimeout the shortest.
const (
	MaxStopTimeout = time.Minute
	MinStopTimeout = 5 * time.Second
)

// Storage configures where images and instances live.
type Storage struct {
	Path string `yaml:"path"`
}

// QEMU says which QEMU binaries to use.
type QEMU struct {
	Binary    string   `yaml:"binary"`
	Img       string   `yaml:"img"`
	Accel     string   `yaml:"accel"`      // kvm, tcg, or empty to use KVM when /dev/kvm is usable
	ExtraArgs []string `yaml:"extra_args"` // placed before the generated arguments, e.g. ["-L", "/usr/share/qemu"]
	Firmware  Firmware `yaml:"firmware"`
	Swtpm     string   `yaml:"swtpm"` // the software TPM for VMs with tpm: true
}

// Firmware names the UEFI (OVMF) files. Both empty means baryon looks for them: in QEMU's own data
// directories and where distributions put them.
type Firmware struct {
	Code string `yaml:"code"` // read-only firmware code, e.g. /usr/share/OVMF/OVMF_CODE_4M.fd
	Vars string `yaml:"vars"` // template for each VM's own variable store; the same build and size as code
	// SecureVars is the template for VMs with secure_boot: a variable store with the Microsoft keys enrolled
	// (Debian's OVMF_VARS_4M.ms.fd, Fedora's OVMF_VARS.secboot.fd). With code that is an SMM build ("secboot").
	SecureVars string `yaml:"secure_vars"`
}

// Network modes.
const (
	ModeNAT     = "nat"
	ModeBridged = "bridged"
)

// Network describes one baryon network.
type Network struct {
	Mode   string `yaml:"mode"`
	Subnet string `yaml:"subnet,omitempty"`
	Bridge string `yaml:"bridge"`

	// Isolated keeps the guests of a nat network away from the host and from the other baryon networks: from the host they may
	// reach only DHCP, DNS and ping (and get replies to what the host started), and none of the other baryon bridges can be
	// reached from them or reach them. Guests of the same network still see each other, and still reach the internet.
	Isolated bool `yaml:"isolated,omitempty"`

	// Only for nat networks, where baryon itself serves DHCP and DNS.
	Domain string   `yaml:"domain,omitempty"` // search domain; instances resolve as <name>.<domain> (default baryon.internal)
	DNS    []string `yaml:"dns,omitempty"`    // resolvers other names are forwarded to (default: the host's from /etc/resolv.conf)
}

// Images lists where golden images can be downloaded from.
type Images struct {
	Sources []ImageSource `yaml:"sources"`
}

// ImageSource is one downloadable golden image.
type ImageSource struct {
	Name         string `yaml:"name"`
	URL          string `yaml:"url"`
	ChecksumURL  string `yaml:"checksum_url"`
	ChecksumType string `yaml:"checksum_type"`
}

// Source returns the image source with the given name.
func (c *Config) Source(name string) (ImageSource, bool) {
	for _, s := range c.Images.Sources {
		if s.Name == name {
			return s, true
		}
	}
	return ImageSource{}, false
}

// Default returns the built-in configuration.
func Default() *Config {
	c, err := parse(defaultYAML)
	if err != nil {
		// default.yaml is embedded and covered by a test; this cannot happen at runtime.
		panic("config: invalid embedded default: " + err.Error())
	}
	return c
}

// UserDirs are the directories of a daemon that does not run as root: the user's own configuration, data and runtime directories
// (the XDG ones). See docs/user-mode.md.
type UserDirs struct {
	Config  string // $XDG_CONFIG_HOME, else ~/.config
	Data    string // $XDG_DATA_HOME, else ~/.local/share
	Runtime string // $XDG_RUNTIME_DIR, else /run/user/UID
}

// UserDirsFor finds the XDG directories of the user uid, whose home directory is home. A variable that is set must be an absolute path
// (the XDG specification says to ignore one that is not).
func UserDirsFor(getenv func(string) string, uid int, home string) (UserDirs, error) {
	abs := func(name, fallback string) string {
		if v := getenv(name); path.IsAbs(v) {
			return v
		}
		return fallback
	}
	if !path.IsAbs(home) && getenv("XDG_CONFIG_HOME") == "" {
		return UserDirs{}, fmt.Errorf("the home directory of uid %d is %q, not an absolute path, and XDG_CONFIG_HOME is not set", uid, home)
	}
	return UserDirs{
		Config:  abs("XDG_CONFIG_HOME", path.Join(home, ".config")),
		Data:    abs("XDG_DATA_HOME", path.Join(home, ".local", "share")),
		Runtime: abs("XDG_RUNTIME_DIR", fmt.Sprintf("/run/user/%d", uid)),
	}, nil
}

// ConfigFile is the user's own configuration file, read if it exists.
func (d UserDirs) ConfigFile() string { return path.Join(d.Config, "baryon", "config.yaml") }

// Socket is the daemon's API socket: in a directory of its own, so that its runtime files (the sockets of the guests) are there too.
func (d UserDirs) Socket() string { return path.Join(d.Runtime, "baryon", "baryon.sock") }

// Storage is where images and instances are kept.
func (d UserDirs) Storage() string { return path.Join(d.Data, "baryon") }

// Load reads a configuration file on top of the defaults and validates the result.
// An empty path returns the defaults.
func Load(file string) (*Config, error) { return LoadFor(file, nil) }

// LoadFor is Load for a daemon that is not root when user is not nil: the defaults are the user's directories, no group, and no
// networks (the networks need the helper of docs/user-mode.md), and the file the user writes goes on top of those.
func LoadFor(file string, user *UserDirs) (*Config, error) {
	c := Default()
	if user != nil {
		c.Daemon.Socket = user.Socket()
		c.Daemon.Group = ""
		c.Storage.Path = user.Storage()
		c.Networks = map[string]Network{}
		c.Firewall = "off"
		c.userMode = true
	}
	if file == "" {
		return c, c.Validate()
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if err := decode(data, c); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

func parse(data []byte) (*Config, error) {
	c := &Config{}
	if err := decode(data, c); err != nil {
		return nil, err
	}
	return c, c.Validate()
}

// decode rejects unknown keys so that typos are errors, not silent defaults.
func decode(data []byte, into *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

var (
	nameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	ifaceRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,14}$`) // IFNAMSIZ-1
	domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	checksum = map[string]bool{"sha256": true, "sha512": true}
)

// Validate checks the configuration and reports every problem found.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if !path.IsAbs(c.Daemon.Socket) {
		add("daemon.socket must be an absolute path, got %q", c.Daemon.Socket)
	}
	if t := c.Daemon.StopTimeout; t < MinStopTimeout || t > MaxStopTimeout {
		add("daemon.stop_timeout must be between %s and %s, got %s", MinStopTimeout, MaxStopTimeout, t)
	}
	if c.Firewall != "auto" && c.Firewall != "off" {
		add("firewall must be %q or %q, got %q", "auto", "off", c.Firewall)
	}
	if c.QEMU.Binary == "" || c.QEMU.Img == "" {
		add("qemu.binary and qemu.img must not be empty")
	}
	if (c.QEMU.Firmware.Code == "") != (c.QEMU.Firmware.Vars == "") {
		add("qemu.firmware: code and vars are set together (they must be a matching pair)")
	}
	if c.QEMU.Firmware.SecureVars != "" && c.QEMU.Firmware.Code == "" {
		add("qemu.firmware.secure_vars needs code and vars too")
	}
	if c.QEMU.Swtpm == "" {
		add("qemu.swtpm must not be empty")
	}
	for k, p := range map[string]string{"code": c.QEMU.Firmware.Code, "vars": c.QEMU.Firmware.Vars, "secure_vars": c.QEMU.Firmware.SecureVars} {
		if p != "" && !path.IsAbs(p) {
			add("qemu.firmware.%s must be an absolute path, got %q", k, p)
		}
	}
	if a := c.QEMU.Accel; a != "" && a != "kvm" && a != "tcg" {
		add("qemu.accel must be kvm, tcg or empty, got %q", a)
	}
	if !path.IsAbs(c.Storage.Path) {
		add("storage.path must be an absolute path, got %q", c.Storage.Path)
	}
	if s := c.Podman.Socket; s != "" {
		if p, ok := strings.CutPrefix(s, "unix://"); !ok || !path.IsAbs(p) {
			add("podman.socket %q must be unix:///absolute/path", s)
		}
	}
	for name, n := range c.Networks {
		if c.userMode {
			c.validateUserNetwork(name, n, add)
		} else {
			c.validateNetwork(name, n, add)
		}
	}
	if c.Daemon.Helper != "" && !path.IsAbs(c.Daemon.Helper) {
		add("daemon.helper must be an absolute path, got %q", c.Daemon.Helper)
	}

	seen := map[string]bool{}
	for i, s := range c.Images.Sources {
		where := fmt.Sprintf("images.sources[%d] (%s)", i, s.Name)
		if !nameRe.MatchString(s.Name) {
			add("%s: name must match %s", where, nameRe)
		}
		if seen[s.Name] {
			add("%s: duplicate name", where)
		}
		seen[s.Name] = true
		for field, v := range map[string]string{"url": s.URL, "checksum_url": s.ChecksumURL} {
			if u, err := url.Parse(v); err != nil || u.Scheme != "https" || u.Host == "" {
				add("%s: %s must be an https URL, got %q", where, field, v)
			}
		}
		if !checksum[s.ChecksumType] {
			add("%s: checksum_type must be sha256 or sha512, got %q", where, s.ChecksumType)
		}
	}
	return errors.Join(errs...)
}

// validateUserNetwork checks a network of a user's own configuration: which networks there are, where, and what they are is the
// administrator's (the helper's policy); the user may name the domain and the resolvers of the ones they use.
func (c *Config) validateUserNetwork(name string, n Network, add func(string, ...any)) {
	where := "networks." + name
	if !nameRe.MatchString(name) {
		add("%s: name must match %s", where, nameRe)
	}
	if n.Mode != "" || n.Subnet != "" || n.Bridge != "" || n.Isolated {
		add("%s: mode, subnet, bridge and isolated come from the administrator's /etc/baryon/networks.yaml, not from your configuration; only domain and dns are yours", where)
	}
	if n.Domain != "" && (len(n.Domain) > 253 || !domainRe.MatchString(n.Domain)) {
		add("%s: domain %q is not a valid lower-case DNS name", where, n.Domain)
	}
	for _, a := range n.DNS {
		if _, err := netip.ParseAddr(a); err != nil {
			add("%s: dns entry %q is not an IP address", where, a)
		}
	}
}

// ValidateNetworks checks networks as the daemon's own configuration would, for a file that lists them elsewhere (the helper's).
func ValidateNetworks(networks map[string]Network) error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	c := &Config{}
	for name, n := range networks {
		c.validateNetwork(name, n, add)
	}
	return errors.Join(errs...)
}

func (c *Config) validateNetwork(name string, n Network, add func(string, ...any)) {
	where := "networks." + name
	if !nameRe.MatchString(name) {
		add("%s: name must match %s", where, nameRe)
	}
	if !ifaceRe.MatchString(n.Bridge) {
		add("%s: bridge %q is not a valid interface name", where, n.Bridge)
	}
	switch n.Mode {
	case ModeNAT:
		p, err := netip.ParsePrefix(n.Subnet)
		switch {
		case err != nil || !p.Addr().Is4():
			add("%s: subnet %q must be an IPv4 CIDR", where, n.Subnet)
		case p.Bits() > 29:
			add("%s: subnet %s is too small (need at least /29)", where, n.Subnet)
		case p != p.Masked():
			add("%s: subnet %s has host bits set (did you mean %s?)", where, n.Subnet, p.Masked())
		}
		if n.Domain != "" && (len(n.Domain) > 253 || !domainRe.MatchString(n.Domain)) {
			add("%s: domain %q is not a valid lower-case DNS name", where, n.Domain)
		}
		for _, a := range n.DNS {
			if _, err := netip.ParseAddr(a); err != nil {
				add("%s: dns entry %q is not an IP address", where, a)
			}
		}
	case ModeBridged:
		if n.Isolated {
			add("%s: isolated is only for nat networks (a bridged network is the host network's business)", where)
		}
		if n.Subnet != "" {
			add("%s: subnet is not allowed in bridged mode (addresses come from the host network)", where)
		}
		if n.Domain != "" || len(n.DNS) > 0 {
			add("%s: domain and dns are not allowed in bridged mode (the host network provides them)", where)
		}
	default:
		add("%s: mode must be %q or %q, got %q", where, ModeNAT, ModeBridged, n.Mode)
	}
}
