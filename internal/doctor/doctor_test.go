package doctor

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/htcosta/bunk/internal/config"
)

// host describes a machine for the checks.
type host struct {
	have      map[string]bool // paths that exist (devices, binaries by name)
	kvmDenied bool
	root      bool
	cmds      map[string]string // "name args" -> output; absent means the command fails
	selinux   string
	free      uint64
	engine    string
	daemon    string
	vvfat     bool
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
			return nil, errors.New("no such file")
		},
		Euid:     func() int { return map[bool]int{true: 0, false: 1000}[h.root] },
		FreeDisk: func(string) (uint64, error) { return h.free, nil },
		Engine: func(context.Context, []string) (string, error) {
			if h.engine == "" {
				return "", errors.New("no container engine answered")
			}
			return h.engine, nil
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
		root: true, free: 100 << 30, engine: "/run/podman/podman.sock", daemon: "1.2.3", vvfat: true,
		have: map[string]bool{"bin:qemu-system-x86_64": true, "bin:qemu-img": true, "bin:swtpm": true, "/dev/kvm": true, "/dev/vhost-vsock": true,
			"/dev/net/tun": true, "/var/lib/bunk": true, "/run/bunk/bunk.sock": true},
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

func TestActiveFirewallsAreReportedAsHandledOrNot(t *testing.T) {
	h := healthy()
	h.cmds["firewall-cmd --state"] = "running\n"
	h.cmds["ufw status"] = "Status: active\n"
	h.cmds["iptables -S DOCKER-USER"] = "-N DOCKER-USER\n"
	got := run(t, h, nil)
	for _, b := range []string{"firewalld", "ufw", "docker"} {
		if r := got["firewall "+b]; r.Level != OK || !strings.Contains(r.Detail, "trusts the bunk bridges") {
			t.Errorf("%s: %+v", b, r)
		}
	}
	got = run(t, h, func(c *config.Config) { c.Firewall = "off" })
	for _, b := range []string{"firewalld", "ufw", "docker"} {
		r := got["firewall "+b]
		if r.Level != Warn || r.Fix == "" || !strings.Contains(r.Fix, "bunk0") {
			t.Errorf("%s with firewall off: %+v", b, r)
		}
	}
}

func TestSELinuxLowStorageAndNoEngineAreNoted(t *testing.T) {
	h := healthy()
	h.selinux, h.free, h.engine = "1\n", 5<<30, ""
	got := run(t, h, nil)
	if got["selinux"].Level != Info || !strings.Contains(got["selinux"].Detail, ":Z") {
		t.Errorf("selinux: %+v", got["selinux"])
	}
	if got["storage"].Level != Warn {
		t.Errorf("storage: %+v", got["storage"])
	}
	if got["container engine"].Level != Info || !strings.Contains(got["container engine"].Fix, "podman") {
		t.Errorf("engine: %+v", got["container engine"])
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
	delete(h.have, "/run/bunk/bunk.sock")
	if r := run(t, h, nil)["daemon"]; r.Level != Info || !strings.Contains(r.Detail, "not running") {
		t.Errorf("not running: %+v", r)
	}
}

func TestNotBeingRootIsSaidAndFirewallsAreNotGuessedAt(t *testing.T) {
	h := healthy()
	h.root = false
	got := run(t, h, nil)
	if got["privileges"].Level != Info || got["firewall"].Level != Info {
		t.Errorf("privileges %+v firewall %+v", got["privileges"], got["firewall"])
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
