// Package doctor checks whether a host can run what baryon offers, and says what to install or change for what it
// cannot. Every check is a question about the host; none changes anything.
package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/firewall"
	"github.com/htcosta/baryon/internal/podman"
	"github.com/htcosta/baryon/internal/qemu"
)

// Level is how much a result matters.
type Level string

const (
	OK   Level = "ok"   // works
	Info Level = "info" // worth knowing
	Warn Level = "warn" // something will not work, or not well
	Fail Level = "FAIL" // baryon cannot work as configured
)

// Result is the answer to one check.
type Result struct {
	Name   string `json:"name"`
	Level  Level  `json:"level"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Deps is how doctor looks at the host; tests replace it.
type Deps struct {
	LookPath func(string) (string, error)
	Run      func(ctx context.Context, name string, args ...string) (string, error)
	Exists   func(path string) bool
	OpenRW   func(path string) error // can this process open the device read-write
	ReadFile func(path string) ([]byte, error)
	Euid     func() int
	FreeDisk func(path string) (uint64, error)
	Podman   func(ctx context.Context, socket string) (string, error) // the socket that answered
	Daemon   func(ctx context.Context, socket string) (version string, err error)
	HasVVFAT func(ctx context.Context, bin string, extra ...string) (bool, error)
	// User is set when the daemon being checked is this user's own (docs/user-mode.md), to their name.
	User string
	// Helper asks the network helper which networks this user may use; only called when User is set.
	Helper func(ctx context.Context, socket string) (networks []string, err error)
}

// SysDeps looks at the real host.
func SysDeps() Deps {
	return Deps{
		LookPath: lookPath,
		Run:      firewall.SysRunner,
		Exists:   func(p string) bool { _, err := os.Stat(p); return err == nil },
		OpenRW: func(p string) error {
			f, err := os.OpenFile(p, os.O_RDWR, 0)
			if err == nil {
				f.Close()
			}
			return err
		},
		ReadFile: os.ReadFile,
		Euid:     os.Geteuid,
		FreeDisk: func(p string) (uint64, error) {
			var st syscall.Statfs_t
			if err := syscall.Statfs(p, &st); err != nil {
				return 0, err
			}
			return st.Bavail * uint64(st.Bsize), nil
		},
		Podman: func(ctx context.Context, socket string) (string, error) {
			c, err := podman.Connect(ctx, socket)
			if err != nil {
				return "", err
			}
			return c.Socket(), nil
		},
		HasVVFAT: qemu.HasVVFAT,
	}
}

func lookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		if _, err := os.Stat(name); err != nil {
			return "", err
		}
		return name, nil
	}
	for _, d := range strings.Split(os.Getenv("PATH")+":/usr/sbin:/sbin:/usr/local/sbin", ":") {
		if st, err := os.Stat(filepath.Join(d, name)); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return filepath.Join(d, name), nil
		}
	}
	return "", os.ErrNotExist
}

// Run performs every check against cfg and returns the results in a stable order.
func Run(ctx context.Context, cfg *config.Config, d Deps) []Result {
	var out []Result
	add := func(name string, l Level, detail, fix string) { out = append(out, Result{name, l, detail, fix}) }
	root := d.Euid() == 0
	userMode := d.User != ""
	if root {
		add("privileges", OK, "running as root", "")
	} else if userMode {
		add("privileges", OK, "user mode: baryon runs as "+d.User+", and these checks see what your daemon sees", "")
	} else {
		add("privileges", Info, "not root: checks of firewalls, bridges and devices only say what this user can see", "run bn doctor as root (sudo) for the picture the daemon has")
	}

	// QEMU.
	qbin, err := d.LookPath(cfg.QEMU.Binary)
	if err != nil {
		add("qemu", Fail, fmt.Sprintf("%s not found", cfg.QEMU.Binary), "install QEMU: qemu-system-x86 (Debian, Ubuntu) or qemu-kvm (AlmaLinux, Rocky, Fedora)")
	} else {
		ver, _ := d.Run(ctx, qbin, append(append([]string{}, cfg.QEMU.ExtraArgs...), "--version")...)
		add("qemu", OK, firstLine(ver, qbin), "")
		if ok, err := d.HasVVFAT(ctx, qbin, cfg.QEMU.ExtraArgs...); err == nil && !ok {
			add("qemu vvfat", Info, "this QEMU has no vvfat driver: cloud-init data reaches guests as an ISO image instead (works the same)", "")
		}
		if m, err := d.Run(ctx, qbin, append(append([]string{}, cfg.QEMU.ExtraArgs...), "-machine", "help")...); err == nil && !strings.Contains(m, "microvm") {
			add("qemu microvm", Warn, "this QEMU has no microvm machine type: microVMs will not start", "use a QEMU build that includes it (the distributions' qemu-system-x86 does)")
		}
	}
	if _, err := d.LookPath(cfg.QEMU.Img); err != nil {
		add("qemu-img", Fail, fmt.Sprintf("%s not found", cfg.QEMU.Img), "install qemu-utils (Debian, Ubuntu) or qemu-img (AlmaLinux, Rocky, Fedora)")
	} else {
		add("qemu-img", OK, "found", "")
	}

	// Acceleration, firmware and devices.
	switch {
	case !d.Exists("/dev/kvm"):
		add("kvm", Warn, "/dev/kvm is missing: guests run under software emulation, many times slower", "enable virtualization in the firmware setup; modprobe kvm_intel or kvm_amd; inside a VM, enable nested virtualization")
	case d.OpenRW("/dev/kvm") != nil && userMode:
		add("kvm", Warn, "/dev/kvm exists but you cannot open it: guests run under software emulation", "sudo usermod -aG kvm "+d.User+", then log out and in again")
	case d.OpenRW("/dev/kvm") != nil:
		add("kvm", Warn, "/dev/kvm exists but this user cannot open it (the daemon as root can)", "add the daemon's user to the kvm group, or run it as root")
	default:
		add("kvm", OK, "/dev/kvm is usable", "")
	}
	if fw, ok := qemu.FindFirmware(qemu.DataDirs(cfg.QEMU.ExtraArgs)...); ok || cfg.QEMU.Firmware.Code != "" {
		code := fw.Code
		if cfg.QEMU.Firmware.Code != "" {
			code = cfg.QEMU.Firmware.Code
		}
		add("uefi firmware", OK, code, "")
	} else {
		add("uefi firmware", Warn, "no OVMF found: new VMs boot with BIOS, and Windows or Secure Boot guests are not possible", "install edk2-ovmf (AlmaLinux, Fedora) or ovmf (Debian, Ubuntu), or set qemu.firmware in the configuration")
	}
	// Secure Boot and TPM, which Windows 11 needs both of.
	fw := qemu.Firmware{Code: cfg.QEMU.Firmware.Code, Vars: cfg.QEMU.Firmware.Vars, SecureVars: cfg.QEMU.Firmware.SecureVars}
	if fw.Code == "" {
		fw, _ = qemu.FindFirmware(qemu.DataDirs(cfg.QEMU.ExtraArgs)...)
	}
	switch {
	case fw.SecureBootReady():
		add("secure boot", OK, "OVMF with an SMM build and enrolled keys: VMs can use secure_boot", "")
	case fw.Code != "":
		add("secure boot", Info, "this OVMF cannot enforce Secure Boot (needs a *.secboot.fd code and a variable store with Microsoft's keys): secure_boot VMs are refused",
			"install the ovmf package (Debian, Ubuntu) or edk2-ovmf (AlmaLinux, Fedora), or name the files in qemu.firmware (code, vars, secure_vars)")
	}
	if _, err := d.LookPath(cfg.QEMU.Swtpm); err == nil {
		add("tpm", OK, cfg.QEMU.Swtpm+" found: VMs can have a TPM 2.0 (tpm: true)", "")
	} else {
		add("tpm", Info, cfg.QEMU.Swtpm+" not found: VMs with tpm: true will not start (Windows 11 needs one)", "install swtpm (Debian, Ubuntu, AlmaLinux and Fedora call it swtpm)")
	}
	if userMode && d.Exists("/dev/vhost-vsock") && d.OpenRW("/dev/vhost-vsock") != nil {
		add("vsock", Warn, "you cannot open /dev/vhost-vsock: bn exec will not reach VMs", "log in at the machine (install.sh --user-mode gives that seat the device), or sudo usermod -aG kvm "+d.User+" and log in again")
	} else if d.Exists("/dev/vhost-vsock") {
		add("vsock", OK, "/dev/vhost-vsock exists: bn exec works in VMs", "")
	} else {
		add("vsock", Info, "no /dev/vhost-vsock: bn exec will not reach VMs (containers are unaffected)", "modprobe vhost_vsock (and add it to /etc/modules-load.d/ to keep it)")
	}
	if d.Exists("/dev/net/tun") {
		add("tun", OK, "/dev/net/tun exists", "")
	} else {
		add("tun", Warn, "no /dev/net/tun: VMs cannot join baryon networks (the 'user' network still works)", "modprobe tun")
	}

	// Firewall.
	f := &firewall.Firewall{Run: d.Run}
	if active := f.Active(ctx); len(active) > 0 {
		for _, a := range active {
			if userMode {
				add("firewall "+a, Info, a+" is active: the network helper lets its bridges through, unless /etc/baryon/networks.yaml says firewall: off", "")
			} else if cfg.Firewall == "off" {
				add("firewall "+a, Warn, a+" is active and firewall is off in the configuration: baryon's bridges will be filtered (no DHCP, DNS or forwarding for guests)", fixFor(a))
			} else {
				add("firewall "+a, OK, a+" is active: the daemon trusts the baryon bridges in it while it runs (firewall: auto)", "")
			}
		}
	} else if userMode {
		add("firewall", Info, "the network helper looks after the firewall for its bridges", "")
	} else if !root {
		add("firewall", Info, "firewalls cannot be queried without root", "")
	} else {
		add("firewall", OK, "no firewalld or ufw in the way", "")
	}

	// Containers.
	if sock, err := d.Podman(ctx, cfg.Podman.Socket); err != nil {
		fix := "install podman and systemctl enable --now podman.socket"
		if userMode {
			fix = "install podman and systemctl --user enable --now podman.socket, then systemctl --user try-restart baryon"
		}
		add("Podman", Info, "none answered: containers are unavailable ("+shorten(err.Error())+")", fix)
	} else {
		add("Podman", OK, sock, "")
	}
	if b, err := d.ReadFile("/sys/fs/selinux/enforce"); err == nil && strings.TrimSpace(string(b)) == "1" {
		add("selinux", Info, "SELinux is enforcing: container volumes need the :Z (private) or :z (shared) option, e.g. -v /srv/site:/site:ro,Z", "")
	}

	// Storage and the daemon.
	if free, err := d.FreeDisk(cfg.Storage.Path); err == nil {
		gib := free >> 30
		l := OK
		fix := ""
		if gib < 20 {
			l, fix = Warn, "free some space or point storage.path at a bigger disk: images are hundreds of MiB and every instance has a disk"
		}
		add("storage", l, fmt.Sprintf("%s: %d GiB free", cfg.Storage.Path, gib), fix)
	} else if !d.Exists(cfg.Storage.Path) {
		add("storage", Info, cfg.Storage.Path+" does not exist yet (the daemon creates it)", "")
	}
	if userMode {
		checkHelper(ctx, cfg, d, add)
		if d.Exists("/var/lib/systemd/linger/" + d.User) {
			add("lingering", OK, "on: your daemon and guests keep running when you log out", "")
		} else {
			add("lingering", Info, "off: logging out stops your daemon and its guests (locking the screen does not)", "loginctl enable-linger")
		}
	}
	if d.Daemon != nil {
		if v, err := d.Daemon(ctx, cfg.Daemon.Socket); err == nil {
			add("daemon", OK, "running, version "+v, "")
		} else if userMode && d.Exists(cfg.Daemon.Socket) {
			add("daemon", Warn, "its socket exists but it does not answer ("+shorten(err.Error())+")", "journalctl --user -u baryon")
		} else if userMode {
			add("daemon", Info, "not running", "systemctl --user start baryon.socket (after install.sh --user-mode), or bn daemon")
		} else if d.Exists(cfg.Daemon.Socket) {
			add("daemon", Warn, "its socket exists but cannot be used by this user ("+shorten(err.Error())+")", fmt.Sprintf("add yourself to the %q group and log in again, or use sudo", cfg.Daemon.Group))
		} else {
			add("daemon", Info, "not running", "systemctl enable --now baryon (after packaging/install.sh), or bn daemon")
		}
	}
	return out
}

// checkHelper asks the network helper, as this user, what it lets them use.
func checkHelper(ctx context.Context, cfg *config.Config, d Deps, add func(string, Level, string, string)) {
	const restart = "systemctl --user try-restart baryon (the daemon asks for its networks when it starts)"
	nets, err := d.Helper(ctx, cfg.Daemon.Helper)
	switch {
	case err != nil && !d.Exists(cfg.Daemon.Helper):
		add("network helper", Warn, "not there ("+cfg.Daemon.Helper+"): no baryon networks, no published container links", "sudo ./install.sh --user-mode, then "+restart)
	case err != nil:
		add("network helper", Warn, "does not answer ("+shorten(err.Error())+")", "journalctl -u baryon-netd (often a mistake in /etc/baryon/networks.yaml), then sudo systemctl reset-failed baryon-netd.service baryon-netd.socket; sudo systemctl restart baryon-netd.socket")
	case len(nets) == 0:
		add("network helper", Warn, "answers, but no network allows "+d.User, "add "+d.User+" to a network's users in /etc/baryon/networks.yaml, sudo systemctl try-restart baryon-netd, then "+restart)
	default:
		add("network helper", OK, "answers; you may use: "+strings.Join(nets, ", "), "")
	}
}

func fixFor(backend string) string {
	switch backend {
	case firewall.Firewalld:
		return "firewall-cmd --zone=trusted --change-interface=baryon0 (and again after a reload), or set firewall: auto"
	case firewall.UFW:
		return "ufw allow in on baryon0 && ufw route allow in on baryon0, or set firewall: auto"
	}
	return "set firewall: auto"
}

func firstLine(s, fallback string) string {
	if l, _, _ := strings.Cut(strings.TrimSpace(s), "\n"); l != "" {
		return l
	}
	return fallback
}

func shorten(s string) string {
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}

// Failed reports whether any check failed outright.
func Failed(rs []Result) bool {
	for _, r := range rs {
		if r.Level == Fail {
			return true
		}
	}
	return false
}
