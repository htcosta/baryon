package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultIsValid(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"debian-13", "debian-12", "almalinux-10", "almalinux-9"} {
		if _, ok := c.Source(name); !ok {
			t.Errorf("default config has no image source %q", name)
		}
	}
	if n := c.Networks["default"]; n.Mode != ModeNAT || n.Bridge != "baryon0" {
		t.Errorf("default network = %+v", n)
	}
}

func load(t *testing.T, content string) (*Config, error) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(f)
}

func TestLoadOverridesOnlyWhatIsSet(t *testing.T) {
	c, err := load(t, "storage:\n  path: /data/baryon\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Storage.Path != "/data/baryon" {
		t.Errorf("storage.path = %q", c.Storage.Path)
	}
	if c.Daemon.Group != "baryon" || len(c.Images.Sources) != 4 {
		t.Errorf("defaults lost: %+v", c)
	}
}

func TestLoadEmptyFileKeepsDefaults(t *testing.T) {
	c, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Storage.Path != "/var/lib/baryon" {
		t.Errorf("storage.path = %q", c.Storage.Path)
	}
}

func TestLoadEmptyPath(t *testing.T) {
	c, err := Load("")
	if err != nil || c == nil {
		t.Fatalf("Load(\"\") = %v, %v", c, err)
	}
}

func TestLoadRejects(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"unknown key", "storage:\n  pth: /x\n", "field pth not found"},
		{"relative storage", "storage:\n  path: data\n", "storage.path must be an absolute path"},
		{"http source", "images:\n  sources:\n    - {name: a, url: http://x/a.qcow2, checksum_url: https://x/S, checksum_type: sha256}\n", "url must be an https URL"},
		{"bad checksum type", "images:\n  sources:\n    - {name: a, url: https://x/a, checksum_url: https://x/S, checksum_type: md5}\n", "checksum_type must be sha256 or sha512"},
		{"duplicate source", "images:\n  sources:\n    - {name: a, url: https://x/a, checksum_url: https://x/S, checksum_type: sha256}\n    - {name: a, url: https://x/b, checksum_url: https://x/S, checksum_type: sha256}\n", "duplicate name"},
		{"bad podman socket", "podman:\n  socket: tcp://1.2.3.4:2375\n", "podman.socket"},
		{"nat without subnet", "networks:\n  n: {mode: nat, bridge: br0}\n", "must be an IPv4 CIDR"},
		{"subnet host bits", "networks:\n  n: {mode: nat, subnet: 10.1.2.3/24, bridge: br0}\n", "host bits set (did you mean 10.1.2.0/24?)"},
		{"subnet too small", "networks:\n  n: {mode: nat, subnet: 10.1.2.0/30, bridge: br0}\n", "too small"},
		{"bridged isolated", "networks:\n  n: {mode: bridged, bridge: br0, isolated: true}\n", "isolated is only for nat networks"},
		{"bridged with subnet", "networks:\n  n: {mode: bridged, subnet: 10.1.2.0/24, bridge: br0}\n", "not allowed in bridged mode"},
		{"unknown mode", "networks:\n  n: {mode: routed, bridge: br0}\n", `mode must be "nat" or "bridged"`},
		{"bad accel", "qemu:\n  accel: hvf\n", "qemu.accel must be kvm, tcg or empty"},
		{"empty qemu binary", "qemu:\n  binary: \"\"\n  img: qemu-img\n", "qemu.binary and qemu.img must not be empty"},
		{"bad domain", "networks:\n  n: {mode: nat, subnet: 10.1.2.0/24, bridge: br0, domain: Bad_Domain}\n", "not a valid lower-case DNS name"},
		{"bad dns", "networks:\n  n: {mode: nat, subnet: 10.1.2.0/24, bridge: br0, dns: [not-an-ip]}\n", "is not an IP address"},
		{"bridged with domain", "networks:\n  n: {mode: bridged, bridge: br0, domain: x.internal}\n", "not allowed in bridged mode"},
		{"long bridge name", "networks:\n  n: {mode: bridged, bridge: this-name-is-too-long}\n", "not a valid interface name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestValidateReportsAllProblems(t *testing.T) {
	c := Default()
	c.Daemon.Socket, c.Storage.Path = "rel", "rel"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "daemon.socket") || !strings.Contains(err.Error(), "storage.path") {
		t.Fatalf("err = %v, want both problems", err)
	}
}

func TestQEMUSection(t *testing.T) {
	d := Default()
	if d.QEMU.Binary != "qemu-system-x86_64" || d.QEMU.Img != "qemu-img" || d.QEMU.Accel != "" || len(d.QEMU.ExtraArgs) != 0 {
		t.Errorf("defaults = %+v", d.QEMU)
	}
	c, err := load(t, "qemu:\n  accel: tcg\n  extra_args: [\"-L\", \"/opt/qemu/share\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.QEMU.Accel != "tcg" || len(c.QEMU.ExtraArgs) != 2 || c.QEMU.Binary != "qemu-system-x86_64" {
		t.Errorf("qemu = %+v: set keys must override and unset keys keep their defaults", c.QEMU)
	}
}

func TestNetworkDomainAndDNS(t *testing.T) {
	c, err := load(t, "networks:\n  lab: {mode: nat, subnet: 10.1.2.0/24, bridge: lab0, domain: lab.example, dns: [9.9.9.9, \"2620:fe::fe\"]}\n")
	if err != nil {
		t.Fatal(err)
	}
	n := c.Networks["lab"]
	if n.Domain != "lab.example" || len(n.DNS) != 2 {
		t.Errorf("network = %+v", n)
	}
}

func TestFirewallSettingIsValidated(t *testing.T) {
	if Default().Firewall != "auto" {
		t.Errorf("default firewall = %q", Default().Firewall)
	}
	write := func(body string) string {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	if c, err := Load(write("firewall: off\n")); err != nil || c.Firewall != "off" {
		t.Errorf("off: %v", err)
	}
	if _, err := Load(write("firewall: maybe\n")); err == nil || !strings.Contains(err.Error(), "firewall must be") {
		t.Errorf("maybe: %v", err)
	}
}

func TestStopTimeoutDefaultsToAMinuteAndCannotExceedIt(t *testing.T) {
	if Default().Daemon.StopTimeout != time.Minute {
		t.Errorf("default stop_timeout = %s", Default().Daemon.StopTimeout)
	}
	if c, err := load(t, "daemon:\n  stop_timeout: 20s\n"); err != nil || c.Daemon.StopTimeout != 20*time.Second {
		t.Errorf("20s: %v %v", c, err)
	}
	for _, bad := range []string{"2m", "61s", "1s", "0s"} {
		if _, err := load(t, "daemon:\n  stop_timeout: "+bad+"\n"); err == nil || !strings.Contains(err.Error(), "daemon.stop_timeout must be between 5s and 1m0s") {
			t.Errorf("stop_timeout %s: %v", bad, err)
		}
	}
}

func TestUserDirsFollowXDGAndIgnoreWhatIsNotAbsolute(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	d, err := UserDirsFor(env(nil), 1000, "/home/ann")
	if err != nil || d.Config != "/home/ann/.config" || d.Data != "/home/ann/.local/share" || d.Runtime != "/run/user/1000" {
		t.Fatalf("defaults: %+v %v", d, err)
	}
	if d.ConfigFile() != "/home/ann/.config/baryon/config.yaml" || d.Socket() != "/run/user/1000/baryon/baryon.sock" || d.Storage() != "/home/ann/.local/share/baryon" {
		t.Errorf("paths: %s %s %s", d.ConfigFile(), d.Socket(), d.Storage())
	}
	d, _ = UserDirsFor(env(map[string]string{"XDG_CONFIG_HOME": "/c", "XDG_DATA_HOME": "/d", "XDG_RUNTIME_DIR": "/r"}), 1000, "/home/ann")
	if d.Config != "/c" || d.Data != "/d" || d.Runtime != "/r" {
		t.Errorf("XDG: %+v", d)
	}
	d, _ = UserDirsFor(env(map[string]string{"XDG_DATA_HOME": "relative/dir", "XDG_RUNTIME_DIR": "x"}), 7, "/home/ann")
	if d.Data != "/home/ann/.local/share" || d.Runtime != "/run/user/7" {
		t.Errorf("a variable that is not absolute is ignored: %+v", d)
	}
	if _, err := UserDirsFor(env(nil), 7, ""); err == nil {
		t.Error("no home directory and no XDG_CONFIG_HOME must be an error")
	}
}

func TestLoadForAUser(t *testing.T) {
	d := UserDirs{Config: "/c", Data: "/d", Runtime: "/r"}
	c, err := LoadFor("", &d)
	if err != nil {
		t.Fatal(err)
	}
	if c.Daemon.Socket != "/r/baryon/baryon.sock" || c.Daemon.Group != "" || c.Storage.Path != "/d/baryon" || len(c.Networks) != 0 || c.Firewall != "off" {
		t.Errorf("user defaults: %+v", c)
	}
	if c.QEMU.Binary == "" || len(c.Images.Sources) != 4 {
		t.Errorf("the rest of the defaults must stay: %+v", c)
	}

	f := filepath.Join(t.TempDir(), "config.yaml")
	os.WriteFile(f, []byte("storage:\n  path: /big/disk/baryon\nnetworks:\n  default: {domain: lab.test, dns: [9.9.9.9]}\n"), 0o600)
	c, err = LoadFor(f, &d)
	if err != nil || c.Storage.Path != "/big/disk/baryon" || c.Daemon.Socket != "/r/baryon/baryon.sock" || c.Networks["default"].Domain != "lab.test" || c.Networks["default"].DNS[0] != "9.9.9.9" {
		t.Errorf("the file goes on top of the user's defaults: %+v %v", c, err)
	}
	// what a network is, is the administrator's: not a user's to write
	for _, bad := range []string{"mode: nat", "subnet: 10.9.0.0/24", "bridge: br9", "isolated: true", "domain: Bad_Name", "dns: [nope]"} {
		os.WriteFile(f, []byte("networks:\n  default: {"+bad+"}\n"), 0o600)
		if _, err := LoadFor(f, &d); err == nil {
			t.Errorf("a user's network with %q was accepted", bad)
		}
	}
	os.WriteFile(f, []byte("daemon:\n  helper: relative/netd.sock\n"), 0o600)
	if _, err := LoadFor(f, &d); err == nil {
		t.Error("a helper socket that is not absolute")
	}
	os.WriteFile(f, []byte("daemon:\n  sokcet: /x\n"), 0o600)
	if _, err := LoadFor(f, &d); err == nil {
		t.Error("a typo in a user's file must still be an error")
	}

	// the system's defaults are not touched by any of it
	if c, _ := LoadFor("", nil); c.Daemon.Group != "baryon" || c.Storage.Path != "/var/lib/baryon" || len(c.Networks) != 1 {
		t.Errorf("system defaults: %+v", c)
	}
}
