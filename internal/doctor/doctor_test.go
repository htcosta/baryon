package doctor

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/firewall"
)

// host describes a machine for the checks.
type host struct {
	have      map[string]bool // paths that exist (devices, binaries by name)
	kvmDenied bool
	root      bool
	cmds      map[string]string // "name args" -> output; absent means the command fails
	selinux   string
	free      uint64
	podman    string
	daemon    string
	vvfat     bool
	rules     bool // baryon's file in the quarkos firewall is there
}

func (h host) deps() Deps {
	return Deps{
		LookPath: func(n string) (string, error) {
			if h.have["bin:"+n] {
				return "/usr/bin/" + n, nil
			}
			return "", errors.New("not found")
		},
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			if out, ok := h.cmds[name+" "+strings.Join(args, " ")]; ok {
				return out, nil
			}
			return "", errors.New("exit status 1")
		},
		Exists: func(p string) bool { return h.have[p] },
		OpenRW: func(p string) error {
			if h.kvmDenied {
				return errors.New("permission denied")
			}
			return nil
		},
		ReadFile: func(p string) ([]byte, error) {
			if p == "/sys/fs/selinux/enforce" && h.selinux != "" {
				return []byte(h.selinux), nil
			}
			if p == firewall.File && h.rules {
				return []byte(firewall.Render([]string{"baryon0"})), nil
			}
			return nil, errors.New("no such file")
		},
		Euid:     func() int { return map[bool]int{true: 0, false: 1000}[h.root] },
		FreeDisk: func(string) (uint64, error) { return h.free, nil },
		Podman: func(context.Context, string) (string, error) {
			if h.podman == "" {
				return "", errors.New("no Podman answered")
			}
			return h.podman, nil
		},
		Daemon: func(context.Context, string) (string, error) {
			if h.daemon == "" {
				return "", errors.New("connect: no such file or directory")
			}
			return h.daemon, nil
		},
		HasVVFAT: func(context.Context, string, ...string) (bool, error) { return h.vvfat, nil },
	}
}

func healthy() host {
	return host{
		root: true, free: 100 << 30, podman: "/run/podman/podman.sock", daemon: "1.2.3", vvfat: true,
		have: map[string]bool{"bin:qemu-system-x86_64": true, "bin:qemu-img": true, "bin:swtpm": true, "/dev/kvm": true, "/dev/vhost-vsock": true,
			"/dev/net/tun": true, "/var/lib/baryon": true, "/run/baryon/baryon.sock": true, firewall.Base: true},
		cmds: map[string]string{
			"/usr/bin/qemu-system-x86_64 --version":     "QEMU emulator version 9.1.0\nCopyright",
			"/usr/bin/qemu-system-x86_64 -machine help": "microvm  MicroVM\nq35  Standard PC",
		},
	}
}

func byName(rs []Result) map[string]Result {
	m := map[string]Result{}
	for _, r := range rs {
		m[r.Name] = r
	}
	return m
}

func run(t *testing.T, h host, mut func(*config.Config)) map[string]Result {
	t.Helper()
	cfg := config.Default()
	if mut != nil {
		mut(cfg)
	}
	return byName(Run(context.Background(), cfg, h.deps()))
}

func TestAHealthyHostHasNothingToFix(t *testing.T) {
	h := healthy()
	rs := Run(context.Background(), config.Default(), h.deps())
	for _, r := range rs {
		// OVMF is found by looking at real paths, which the fake host does not cover: the only result that may differ.
		if r.Name == "uefi firmware" {
			continue
		}
		if r.Level == Warn || r.Level == Fail {
			t.Errorf("%s: %s %s", r.Name, r.Level, r.Detail)
		}
	}
	if Failed(rs) {
		t.Error("a healthy host failed")
	}
}

func TestMissingQEMUFailsAndSaysWhatToInstall(t *testing.T) {
	h := healthy()
	delete(h.have, "bin:qemu-system-x86_64")
	delete(h.have, "bin:qemu-img")
	rs := Run(context.Background(), config.Default(), h.deps())
	got := byName(rs)
	if got["qemu"].Level != Fail || !strings.Contains(got["qemu"].Fix, "qemu-kvm") || got["qemu-img"].Level != Fail {
		t.Errorf("qemu %+v, qemu-img %+v", got["qemu"], got["qemu-img"])
	}
	if !Failed(rs) {
		t.Error("Failed does not see it")
	}
}

func TestMissingDevicesAreWarningsWithTheCommandThatFixesThem(t *testing.T) {
	h := healthy()
	delete(h.have, "/dev/kvm")
	delete(h.have, "/dev/net/tun")
	delete(h.have, "/dev/vhost-vsock")
	got := run(t, h, nil)
	if got["kvm"].Level != Warn || got["tun"].Level != Warn || got["tun"].Fix != "modprobe tun" {
		t.Errorf("kvm %+v tun %+v", got["kvm"], got["tun"])
	}
	if got["vsock"].Level != Info || !strings.Contains(got["vsock"].Fix, "vhost_vsock") {
		t.Errorf("vsock %+v", got["vsock"])
	}
	h = healthy()
	h.kvmDenied = true
	if r := run(t, h, nil)["kvm"]; r.Level != Warn || !strings.Contains(r.Detail, "cannot open") {
		t.Errorf("kvm denied: %+v", r)
	}
}

func TestQEMUWithoutVVFATOrMicrovmIsExplained(t *testing.T) {
	h := healthy()
	h.vvfat = false
	h.cmds["/usr/bin/qemu-system-x86_64 -machine help"] = "q35  Standard PC"
	got := run(t, h, nil)
	if got["qemu vvfat"].Level != Info || !strings.Contains(got["qemu vvfat"].Detail, "ISO") {
		t.Errorf("vvfat: %+v", got["qemu vvfat"])
	}
	if got["qemu microvm"].Level != Warn {
		t.Errorf("microvm: %+v", got["qemu microvm"])
	}
}

func TestTheQuarkosFirewallIsReported(t *testing.T) {
	h := healthy()
	if r := run(t, h, nil)["firewall"]; r.Level != Info || !strings.Contains(r.Detail, "no baryon rules yet") {
		t.Errorf("before the rules are written: %+v", r)
	}
	h.rules = true
	if r := run(t, h, nil)["firewall"]; r.Level != OK || !strings.Contains(r.Detail, "DHCP, DNS and ping") {
		t.Errorf("with the rules: %+v", r)
	}
	if r := run(t, h, func(c *config.Config) { c.Firewall = "off" })["firewall"]; r.Level != Warn || !strings.Contains(r.Fix, "firewall: auto") {
		t.Errorf("firewall off: %+v", r)
	}
	delete(h.have, firewall.Base)
	if r := run(t, h, nil)["firewall"]; r.Level != Warn || !strings.Contains(r.Detail, "quarkos only") {
		t.Errorf("not quarkos: %+v", r)
	}
}

func TestSELinuxLowStorageAndNoPodmanAreNoted(t *testing.T) {
	h := healthy()
	h.selinux, h.free, h.podman = "1\n", 5<<30, ""
	got := run(t, h, nil)
	if got["selinux"].Level != Info || !strings.Contains(got["selinux"].Detail, ":Z") {
		t.Errorf("selinux: %+v", got["selinux"])
	}
	if got["storage"].Level != Warn {
		t.Errorf("storage: %+v", got["storage"])
	}
	if got["Podman"].Level != Info || !strings.Contains(got["Podman"].Fix, "podman") {
		t.Errorf("podman: %+v", got["Podman"])
	}
}

func TestTheDaemonIsRunningNotRunningOrOutOfReach(t *testing.T) {
	h := healthy()
	if r := run(t, h, nil)["daemon"]; r.Level != OK {
		t.Errorf("running: %+v", r)
	}
	h.daemon = ""
	if r := run(t, h, nil)["daemon"]; r.Level != Warn || !strings.Contains(r.Fix, "group") {
		t.Errorf("socket there, not usable: %+v", r)
	}
	delete(h.have, "/run/baryon/baryon.sock")
	if r := run(t, h, nil)["daemon"]; r.Level != Info || !strings.Contains(r.Detail, "not running") {
		t.Errorf("not running: %+v", r)
	}
}

func TestNotBeingRootIsSaid(t *testing.T) {
	h := healthy()
	h.root = false
	got := run(t, h, nil)
	if got["privileges"].Level != Info {
		t.Errorf("privileges %+v", got["privileges"])
	}
}

// userRun is run for somebody's own daemon, whose helper gives them nets or fails with helperErr.
func userRun(t *testing.T, h host, nets []string, helperErr error) map[string]Result {
	t.Helper()
	h.root = false
	cfg, err := config.LoadFor("", &config.UserDirs{Config: "/home/ana/.config", Data: "/home/ana/.local/share", Runtime: "/run/user/1000"})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Daemon.Helper = "/run/baryon/netd.sock"
	d := h.deps()
	d.User = "ana"
	d.Helper = func(context.Context, string) ([]string, error) { return nets, helperErr }
	return byName(Run(context.Background(), cfg, d))
}

func TestAUserWithAWorkingSetupHasNothingToFix(t *testing.T) {
	h := healthy()
	h.have["/var/lib/systemd/linger/ana"] = true
	got := userRun(t, h, []string{"default", "lab"}, nil)
	for name, r := range got {
		if name != "uefi firmware" && (r.Level == Warn || r.Level == Fail) {
			t.Errorf("%s: %s %s", name, r.Level, r.Detail)
		}
	}
	if r := got["network helper"]; r.Level != OK || !strings.Contains(r.Detail, "default, lab") {
		t.Errorf("helper: %+v", r)
	}
	if r := got["lingering"]; r.Level != OK {
		t.Errorf("lingering: %+v", r)
	}
}

func TestAUserIsToldWhatTheirOwnSetupLacks(t *testing.T) {
	h := healthy()
	h.kvmDenied, h.podman, h.daemon = true, "", ""
	got := userRun(t, h, nil, nil)
	for name, want := range map[string]string{
		"kvm": "usermod -aG kvm ana", "vsock": "usermod -aG kvm ana", "Podman": "systemctl --user enable --now podman.socket",
		"network helper": "add ana to", "lingering": "enable-linger", "daemon": "systemctl --user start baryon.socket",
	} {
		if r := got[name]; !strings.Contains(r.Fix, want) {
			t.Errorf("%s: %+v, want a fix with %q", name, r, want)
		}
	}
	refused := errors.New("connection refused")
	if r := userRun(t, h, nil, refused)["network helper"]; r.Level != Warn || !strings.Contains(r.Fix, "install.sh --user-mode") {
		t.Errorf("no helper: %+v", r)
	}
	h.have["/run/baryon/netd.sock"] = true
	if r := userRun(t, h, nil, refused)["network helper"]; r.Level != Warn || !strings.Contains(r.Fix, "journalctl -u baryon-netd") {
		t.Errorf("broken helper: %+v", r)
	}
}

func TestTPMAndSecureBootAreReportedAsTheyAre(t *testing.T) {
	h := healthy()
	got := run(t, h, nil)
	if got["tpm"].Level != OK {
		t.Errorf("tpm: %+v", got["tpm"])
	}
	delete(h.have, "bin:swtpm")
	got = run(t, h, nil)
	if got["tpm"].Level != Info || !strings.Contains(got["tpm"].Fix, "swtpm") {
		t.Errorf("no swtpm: %+v", got["tpm"])
	}
	// Secure Boot readiness follows the configured files.
	dir := t.TempDir()
	code, vars, keys := dir+"/OVMF_CODE_4M.secboot.fd", dir+"/OVMF_VARS_4M.fd", dir+"/OVMF_VARS_4M.ms.fd"
	for _, f := range []string{code, vars, keys} {
		os.WriteFile(f, []byte("x"), 0o644)
	}
	got = run(t, h, func(c *config.Config) { c.QEMU.Firmware = config.Firmware{Code: code, Vars: vars, SecureVars: keys} })
	if got["secure boot"].Level != OK {
		t.Errorf("secure boot ready: %+v", got["secure boot"])
	}
	got = run(t, h, func(c *config.Config) { c.QEMU.Firmware = config.Firmware{Code: code, Vars: vars} })
	if got["secure boot"].Level != Info || !strings.Contains(got["secure boot"].Detail, "cannot enforce") {
		t.Errorf("no keys: %+v", got["secure boot"])
	}
}
