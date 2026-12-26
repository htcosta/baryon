// Package config loads and validates the bunk daemon configuration.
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
	// Firewall says whether the daemon lets its network bridges through the host's firewall (firewalld, ufw):
	// "auto" (the default) does, "off" leaves that to the administrator.
	Firewall string `yaml:"firewall"`
}

// Podman says where Podman's API is. bunk runs containers on Podman and on nothing else.
type Podman struct {
	// Socket is Podman's API socket, unix:///absolute/path. Empty: /run/podman/podman.sock for root, the user's own
	// ($XDG_RUNTIME_DIR/podman/podman.sock, rootless Podman) for anybody else.
	Socket string `yaml:"socket"`
}

// Daemon configures the API socket.
type Daemon struct {
	Socket string `yaml:"socket"`
	Group  string `yaml:"group"`
	// KeepInstances leaves running VMs running when the daemon exits, for the next daemon to take over,
	// instead of shutting them down. The daemon must then not be what stops them: under systemd that means
	// KillMode=process.
	KeepInstances bool `yaml:"keep_instances"`
	// StopTimeout is how long a guest or container gets to shut itself down when it is stopped, by `bunk stop` or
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

// Firmware names the UEFI (OVMF) files. Both empty means bunk looks for them: in QEMU's own data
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

// Network describes one bunk network.
type Network struct {
	Mode   string `yaml:"mode"`
	Subnet string `yaml:"subnet,omitempty"`
	Bridge string `yaml:"bridge"`

	// Isolated keeps the guests of a nat network away from the host and from the other bunk networks: from the host they may
	// reach only DHCP, DNS and ping (and get replies to what the host started), and none of the other bunk bridges can be
	// reached from them or reach them. Guests of the same network still see each other, and still reach the internet.
	Isolated bool `yaml:"isolated,omitempty"`

	// Only for nat networks, where bunk itself serves DHCP and DNS.
	Domain string   `yaml:"domain,omitempty"` // search domain; instances resolve as <name>.<domain> (default bunk.internal)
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

// Load reads a configuration file on top of the defaults and validates the result.
// An empty path returns the defaults.
func Load(file string) (*Config, error) {
	if file == "" {
		return Default(), nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	c := Default()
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
	if c.Daemon.Group == "" {
		add("daemon.group must not be empty")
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
		c.validateNetwork(name, n, add)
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
