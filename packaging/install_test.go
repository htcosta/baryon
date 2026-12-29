// Package packaging holds the systemd unit and the install script, and tests that the script lays things out
// as the unit expects.
package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/netd"
)

// fakeBaryon is a stand-in binary: the script only runs `config show --defaults` and `doctor` on it.
const fakeBaryon = `#!/bin/sh
case "$*" in
"config show --defaults") echo "daemon:"; echo "  group: baryon" ;;
version) echo dev ;;
doctor) echo "doctor ran" ;;
*) exit 1 ;;
esac
`

func script(t *testing.T, dest string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"install.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "DESTDIR="+dest)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func stage(t *testing.T) (dest, binary string) {
	t.Helper()
	dest = t.TempDir()
	binary = filepath.Join(t.TempDir(), "baryon")
	if err := os.WriteFile(binary, []byte(fakeBaryon), 0o755); err != nil {
		t.Fatal(err)
	}
	return dest, binary
}

func TestInstallLaysOutBinaryConfigAndUnit(t *testing.T) {
	dest, binary := stage(t)
	out, err := script(t, dest, "--binary", binary, "--prefix", "/opt/baryon")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if st, err := os.Stat(filepath.Join(dest, "opt/baryon/bin/bn")); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("binary: %v, %v", st, err)
	}
	cfg, err := os.ReadFile(filepath.Join(dest, "etc/baryon/config.yaml"))
	if err != nil || !strings.Contains(string(cfg), "group: baryon") {
		t.Errorf("config: %q, %v", cfg, err)
	}
	unit, err := os.ReadFile(filepath.Join(dest, "etc/systemd/system/baryon.service"))
	if err != nil || !strings.Contains(string(unit), "ExecStart=/opt/baryon/bin/bn daemon") || strings.Contains(string(unit), "@BINDIR@") {
		t.Errorf("unit: %q, %v", unit, err)
	}
	if st, err := os.Stat(filepath.Join(dest, "var/lib/baryon")); err != nil || st.Mode().Perm() != 0o750 {
		t.Errorf("state dir: %v, %v", st, err)
	}
}

func exists(t *testing.T, dest, path string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dest, path))
	return err == nil
}

func TestOnQuarkosTheFirewallRulesDirectoryIsMadeAndUninstallRemovesOurRules(t *testing.T) {
	for _, mode := range [][]string{nil, {"--user-mode"}} {
		dest, binary := stage(t)
		if err := os.MkdirAll(filepath.Join(dest, "etc/nftables"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, "etc/nftables/quarkos.nft"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := script(t, dest, append(mode, "--binary", binary)...); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if !exists(t, dest, "etc/nftables/user.d") {
			t.Fatal("no user.d for the helper to write in")
		}
		for _, f := range []string{"baryon.nft", "10-mine.nft"} {
			if err := os.WriteFile(filepath.Join(dest, "etc/nftables/user.d", f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := script(t, dest, "--uninstall"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if exists(t, dest, "etc/nftables/user.d/baryon.nft") || !exists(t, dest, "etc/nftables/user.d/10-mine.nft") {
			t.Error("uninstall must remove baryon's rules and only those")
		}
	}
}

// On an immutable OS /usr/local may not be writable and the binary lives elsewhere, which then is not on the PATH.
func TestABinaryOutsideTheUsualPathGetsAProfileSnippetAndStaysThereOnUpgrade(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--binary", binary, "--bindir", "/opt/baryon/bin"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	prof, err := os.ReadFile(filepath.Join(dest, "etc/profile.d/baryon.sh"))
	if err != nil || !strings.Contains(string(prof), "/opt/baryon/bin") {
		t.Fatalf("profile snippet: %q, %v", prof, err)
	}
	// Run again without saying where: it upgrades in place instead of moving to the default.
	out, err := script(t, dest, "--binary", binary)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if exists(t, dest, "usr/local/bin/bn") {
		t.Error("the upgrade installed a second binary in /usr/local/bin")
	}
	unit, _ := os.ReadFile(filepath.Join(dest, "etc/systemd/system/baryon.service"))
	if !strings.Contains(string(unit), "ExecStart=/opt/baryon/bin/bn daemon") {
		t.Errorf("the unit moved: %q", unit)
	}
	// Uninstall finds the binary by the unit, not by the default.
	if out, err := script(t, dest, "--uninstall"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, gone := range []string{"opt/baryon/bin/bn", "etc/profile.d/baryon.sh"} {
		if exists(t, dest, gone) {
			t.Errorf("%s survived the uninstall", gone)
		}
	}
}

func TestTheDefaultLocationNeedsNoProfileSnippet(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--binary", binary); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if exists(t, dest, "etc/profile.d/baryon.sh") {
		t.Error("a profile snippet was written for /usr/local/bin")
	}
}

func TestABinaryThatCannotRunIsRefusedBeforeAnythingIsInstalled(t *testing.T) {
	dest, _ := stage(t)
	broken := filepath.Join(t.TempDir(), "baryon")
	os.WriteFile(broken, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	out, err := script(t, dest, "--binary", broken)
	if err == nil || !strings.Contains(out, "does not run") {
		t.Fatalf("%v\n%s", err, out)
	}
	if exists(t, dest, "etc/systemd/system/baryon.service") {
		t.Error("a unit was installed for a binary that does not run")
	}
}

func TestRunningItAgainUpgradesButNeverTouchesTheConfiguration(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--binary", binary); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cfgPath := filepath.Join(dest, "etc/baryon/config.yaml")
	os.WriteFile(cfgPath, []byte("daemon:\n  group: mine\n"), 0o644)
	os.WriteFile(binary, []byte(fakeBaryon+"# v2\n"), 0o755)
	out, err := script(t, dest, "--binary", binary)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if cfg, _ := os.ReadFile(cfgPath); string(cfg) != "daemon:\n  group: mine\n" {
		t.Errorf("the configuration was replaced: %q", cfg)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "usr/local/bin/bn")); !strings.Contains(string(b), "# v2") {
		t.Error("the binary was not upgraded")
	}
	if !strings.Contains(out, "kept your") {
		t.Errorf("output does not say the config was kept:\n%s", out)
	}
}

func TestUninstallKeepsDataUnlessPurged(t *testing.T) {
	dest, binary := stage(t)
	script(t, dest, "--binary", binary)
	if out, err := script(t, dest, "--uninstall"); err != nil || !strings.Contains(out, "kept") {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, gone := range []string{"usr/local/bin/bn", "etc/systemd/system/baryon.service"} {
		if _, err := os.Stat(filepath.Join(dest, gone)); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, kept := range []string{"etc/baryon/config.yaml", "var/lib/baryon"} {
		if _, err := os.Stat(filepath.Join(dest, kept)); err != nil {
			t.Errorf("%s was removed without --purge: %v", kept, err)
		}
	}
	if out, err := script(t, dest, "--uninstall", "--purge", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, gone := range []string{"etc/baryon", "var/lib/baryon"} {
		if _, err := os.Stat(filepath.Join(dest, gone)); err == nil {
			t.Errorf("%s survived --purge", gone)
		}
	}
}

func TestPurgeAsksBeforeDeletingEverything(t *testing.T) {
	dest, binary := stage(t)
	script(t, dest, "--binary", binary)
	cmd := exec.Command("sh", "install.sh", "--uninstall", "--purge")
	cmd.Env = append(os.Environ(), "DESTDIR="+dest)
	cmd.Stdin = strings.NewReader("no\n")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a refused confirmation went through:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dest, "var/lib/baryon")); err != nil {
		t.Error("the data was deleted without a confirmation")
	}
}

func TestMissingBinaryAndBadOptionsAreExplained(t *testing.T) {
	dest := t.TempDir()
	if out, err := script(t, dest, "--binary", "/nonexistent/baryon"); err == nil || !strings.Contains(out, "no baryon binary") {
		t.Errorf("missing binary: %v\n%s", err, out)
	}
	if out, err := script(t, dest, "--bogus"); err == nil || !strings.Contains(out, "unknown option") {
		t.Errorf("bad option: %v\n%s", err, out)
	}
}

// The unit's settings are what makes guests survive the daemon; a careless edit must not lose them.
func TestTheUnitKeepsGuestsAndTheirSocketsAcrossARestart(t *testing.T) {
	b, err := os.ReadFile("baryon.service")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"KillMode=process", "RuntimeDirectoryPreserve=yes", "RuntimeDirectory=baryon", "TimeoutStopSec=90", "ExecStart=@BINDIR@/bn daemon"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("baryon.service lacks %q", want)
		}
	}
}

// The unit is hardened where that costs the daemon nothing, and these directives are the ones that would stop it from running
// QEMU, building bridges and reading the host's disks: a later "hardening" must not add them without a real host to test on.
func TestTheUnitIsHardenedButNotIntoBreakingTheDaemon(t *testing.T) {
	b, err := os.ReadFile("baryon.service")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, _, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(l, "#") {
			set[k] = true
		}
	}
	for _, want := range []string{"LockPersonality", "RestrictRealtime", "RestrictSUIDSGID", "SystemCallArchitectures"} {
		if !set[want] {
			t.Errorf("baryon.service lacks %s", want)
		}
	}
	for _, bad := range []string{"ProtectHome", "ProtectKernelTunables", "ProtectKernelModules", "MemoryDenyWriteExecute", "NoNewPrivileges", "PrivateTmp", "ProtectSystem", "PrivateDevices", "PrivateNetwork"} {
		if set[bad] {
			t.Errorf("baryon.service sets %s, which breaks QEMU, the bridges or the shared sockets", bad)
		}
	}
}

// The release tarball unpacks into a tree whose ./install.sh finds the binary and the unit beside it.
func TestTheReleaseTarballInstallsFromWhereItUnpacks(t *testing.T) {
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		t.Skip("no release tarball for " + arch)
	}
	dist := t.TempDir()
	// a stale tarball of another version in the directory is not vouched for by the new SHA256SUMS
	if err := os.WriteFile(filepath.Join(dist, "baryon-0.0.1-linux-"+arch+".tar.gz"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := packageScript(dist, "1.2.3-test", arch); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	name := "baryon-1.2.3-test-linux-" + arch
	sums, err := os.ReadFile(filepath.Join(dist, "SHA256SUMS"))
	if err != nil || !strings.Contains(string(sums), name+".tar.gz") || strings.Contains(string(sums), "0.0.1") {
		t.Fatalf("SHA256SUMS must list exactly what was built: %q, %v", sums, err)
	}
	unpacked := t.TempDir()
	if out, err := exec.Command("tar", "-xzf", filepath.Join(dist, name+".tar.gz"), "-C", unpacked).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	tree := filepath.Join(unpacked, name)
	if out, err := exec.Command(filepath.Join(tree, "bin/bn"), "version").CombinedOutput(); err != nil || !strings.Contains(string(out), "1.2.3-test") {
		t.Fatalf("bn version: %q, %v", out, err)
	}
	dest := t.TempDir()
	cmd := exec.Command("sh", "install.sh", "--prefix", "/opt/baryon")
	cmd.Dir = tree
	cmd.Env = append(os.Environ(), "DESTDIR="+dest)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install from the tarball: %v\n%s", err, out)
	}
	for _, f := range []string{"opt/baryon/bin/bn", "etc/baryon/config.yaml", "etc/systemd/system/baryon.service"} {
		if !exists(t, dest, f) {
			t.Errorf("%s not installed", f)
		}
	}
	dest = t.TempDir()
	cmd = exec.Command("sh", "install.sh", "--user-mode")
	cmd.Dir = tree
	cmd.Env = append(os.Environ(), "DESTDIR="+dest)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("user mode from the tarball: %v\n%s", err, out)
	}
	for _, f := range userModeFiles {
		if !exists(t, dest, f) {
			t.Errorf("%s not installed", f)
		}
	}
}

func read(t *testing.T, dest, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dest, path))
	if err != nil {
		t.Error(err)
	}
	return string(b)
}

var userModeFiles = []string{
	"etc/systemd/system/baryon-netd.socket", "etc/systemd/system/baryon-netd.service",
	"etc/systemd/user/baryon.socket", "etc/systemd/user/baryon.service",
	"etc/udev/rules.d/60-baryon.rules", "etc/modules-load.d/baryon.conf",
}

func TestUserModeInstallsTheHelperTheUserUnitsAndAPolicy(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--user-mode", "--binary", binary, "--prefix", "/opt/baryon", "--add-user", "ana"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, f := range userModeFiles {
		if !exists(t, dest, f) {
			t.Errorf("%s not installed", f)
		}
	}
	// nothing of the system daemon
	for _, f := range []string{"etc/systemd/system/baryon.service", "etc/baryon/config.yaml", "var/lib/baryon"} {
		if exists(t, dest, f) {
			t.Errorf("user mode installed %s", f)
		}
	}
	for unit, exec := range map[string]string{"etc/systemd/system/baryon-netd.service": "netd", "etc/systemd/user/baryon.service": "daemon"} {
		if got := read(t, dest, unit); !strings.Contains(got, "\nExecStart=/opt/baryon/bin/bn "+exec+"\n") || strings.Contains(got, "@BINDIR@") {
			t.Errorf("%s: %q", unit, got)
		}
	}
	// what was written is a policy the helper takes
	p, err := netd.ParsePolicy([]byte(read(t, dest, "etc/baryon/networks.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	if users := p.Networks["default"].Users; len(p.Networks) != 1 || !slices.Equal(users, []string{"@wheel", "ana"}) {
		t.Errorf("policy: %+v", p.Networks)
	}
	if st, err := os.Stat(filepath.Join(dest, "etc/baryon/networks.yaml")); err != nil || st.Mode().Perm() != 0o644 {
		t.Errorf("the helper refuses a policy others can write: %v, %v", st, err)
	}
}

func TestUserModeUpgradesInPlaceAndKeepsThePolicy(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--user-mode", "--binary", binary, "--bindir", "/opt/baryon/bin"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	policy := filepath.Join(dest, "etc/baryon/networks.yaml")
	os.WriteFile(policy, []byte("# mine\n"), 0o644)
	// without saying --user-mode or where: it stays what it was
	out, err := script(t, dest, "--binary", binary)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := read(t, dest, "etc/baryon/networks.yaml"); got != "# mine\n" {
		t.Errorf("the policy was replaced: %q", got)
	}
	if exists(t, dest, "etc/systemd/system/baryon.service") || exists(t, dest, "usr/local/bin/bn") {
		t.Errorf("the upgrade changed the way baryon is installed:\n%s", out)
	}
}

func TestTheTwoWaysOfRunningBaryonDoNotMix(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--binary", binary); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err := script(t, dest, "--user-mode", "--binary", binary)
	if err == nil || !strings.Contains(out, "one of the two") {
		t.Fatalf("want a refusal: %v\n%s", err, out)
	}
	for _, f := range userModeFiles {
		if exists(t, dest, f) {
			t.Errorf("%s was installed although the install was refused", f)
		}
	}
}

func TestUserModeUninstallKeepsThePolicyUnlessPurged(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--user-mode", "--binary", binary, "--prefix", "/opt/baryon"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := script(t, dest, "--uninstall"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, f := range append([]string{"opt/baryon/bin/bn", "etc/profile.d/baryon.sh"}, userModeFiles...) {
		if exists(t, dest, f) {
			t.Errorf("%s survived the uninstall", f)
		}
	}
	if !exists(t, dest, "etc/baryon/networks.yaml") {
		t.Error("the policy was removed without --purge")
	}
	if out, err := script(t, dest, "--uninstall", "--purge", "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if exists(t, dest, "etc/baryon") {
		t.Error("etc/baryon survived --purge")
	}
}

// The clients look for these sockets, and a unit that listens anywhere else makes a daemon nobody finds.
func TestTheUnitsOfUserModeListenWhereTheClientsLook(t *testing.T) {
	for unit, wants := range map[string][]string{
		"baryon-netd.socket": {"ListenStream=" + netd.DefaultSocket, "SocketMode=0666"},
		"user/baryon.socket": {"ListenStream=%t/baryon/baryon.sock", "SocketMode=0600", "DirectoryMode=0700"},
		// guests keep running across a restart of the daemon
		"user/baryon.service": {"KillMode=process", "TimeoutStopSec=90"},
		// what the helper needs of a sandbox: its devices, its sysctl, another user's network namespace
		"baryon-netd.service": {"DeviceAllow=/dev/net/tun rw", "CAP_SYS_PTRACE", "RestrictNamespaces=net"},
	} {
		got := read(t, ".", unit)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %q", unit, want)
			}
		}
		if unit == "baryon-netd.service" && strings.Contains(got, "\nProtectKernelTunables=") {
			t.Error("the helper turns on net.ipv4.ip_forward: ProtectKernelTunables would stop it")
		}
	}
}

// packageScript runs package.sh into dist. Without GNU tar the build is only allowed for local use, as a developer would.
func packageScript(dist string, args ...string) (string, error) {
	cmd := exec.Command("sh", append([]string{"package.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "DIST="+dist, "BARYON_ALLOW_NONREPRODUCIBLE=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func hasGNUTar() bool {
	out, err := exec.Command("tar", "--version").Output()
	return err == nil && strings.Contains(string(out), "GNU")
}

func TestWithoutGNUTarTheReleaseBuildIsRefused(t *testing.T) {
	if hasGNUTar() {
		t.Skip("GNU tar is here, so nothing is refused")
	}
	cmd := exec.Command("sh", "package.sh", "1.2.3-test", runtime.GOARCH)
	cmd.Env = append(os.Environ(), "DIST="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "GNU tar is needed") {
		t.Fatalf("want a refusal, got %v\n%s", err, out)
	}
}

func TestTwoBuildsOfTheSameCommitAreIdentical(t *testing.T) {
	if !hasGNUTar() {
		t.Skip("reproducible tarballs need GNU tar")
	}
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		t.Skip("no release tarball for " + arch)
	}
	var sums [2]string
	for i := range sums {
		dist := t.TempDir()
		if out, err := packageScript(dist, "1.2.3-test", arch); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		b, _ := os.ReadFile(filepath.Join(dist, "SHA256SUMS"))
		sums[i] = string(b)
	}
	if sums[0] != sums[1] {
		t.Errorf("the same commit built twice gave different tarballs:\n%s%s", sums[0], sums[1])
	}
}

func scriptWith(t *testing.T, dest string, env []string, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"install.sh"}, args...)...)
	cmd.Env = append(append(os.Environ(), "DESTDIR="+dest), env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func installedVersion(t *testing.T, dest string) string {
	t.Helper()
	out, err := exec.Command(filepath.Join(dest, "opt/baryon/bin/bn"), "version").Output()
	if err != nil {
		return "does not run: " + err.Error()
	}
	return strings.TrimSpace(string(out))
}

// The new binary used to be moved over the old one and only then run, so an arm64 tarball on an amd64 host, or a noexec
// mount, left an upgraded host whose daemon would not start again.
func TestAnUpgradeWithABinaryThatDoesNotRunLeavesTheInstalledOneAlone(t *testing.T) {
	dest, binary := stage(t)
	if out, err := script(t, dest, "--binary", binary, "--prefix", "/opt/baryon"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	broken := filepath.Join(t.TempDir(), "baryon")
	os.WriteFile(broken, []byte("#!/bin/sh\nexit 126\n"), 0o755)
	out, err := script(t, dest, "--binary", broken, "--prefix", "/opt/baryon")
	if err == nil || !strings.Contains(out, "does not run on this host") {
		t.Fatalf("the upgrade must be refused: %v\n%s", err, out)
	}
	if got := installedVersion(t, dest); got != "dev" {
		t.Errorf("the installed binary was replaced: it says %q", got)
	}
	if exists(t, dest, "opt/baryon/bin/bn.new") {
		t.Error("the refused binary was left beside the installed one")
	}
}

func TestAnUninstallThatIsRefusedRemovesNothing(t *testing.T) {
	dest, binary := stage(t)
	script(t, dest, "--binary", binary, "--prefix", "/opt/baryon")
	for name, stdin := range map[string]string{"an answer of no": "no\n", "no answer at all": ""} {
		out, err := scriptWith(t, dest, nil, stdin, "--uninstall", "--purge")
		if err == nil {
			t.Fatalf("%s: the purge went through:\n%s", name, out)
		}
		for _, p := range []string{"opt/baryon/bin/bn", "etc/systemd/system/baryon.service", "etc/baryon/config.yaml", "var/lib/baryon"} {
			if !exists(t, dest, p) {
				t.Errorf("%s: %s was removed although the purge was refused", name, p)
			}
		}
	}
}

// A guest that is still running (daemon.keep_instances, or a stop that failed) must not have its disk deleted.
func TestPurgeRefusesWhileAGuestIsStillRunning(t *testing.T) {
	dest, binary := stage(t)
	script(t, dest, "--binary", binary, "--prefix", "/opt/baryon")
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Skip("no sleep command:", err)
	}
	t.Cleanup(func() { sleeper.Process.Kill(); sleeper.Wait() })
	run := t.TempDir()
	if err := os.MkdirAll(filepath.Join(run, "instances", "web1"), 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(run, "instances", "web1", "pid")
	os.WriteFile(pidFile, []byte(strconv.Itoa(sleeper.Process.Pid)+"\n"), 0o644)
	env := []string{"BARYON_RUNDIR=" + run}

	out, err := scriptWith(t, dest, env, "", "--uninstall", "--purge", "--yes")
	if err == nil || !strings.Contains(out, "web1") || !strings.Contains(out, "still running") {
		t.Fatalf("the purge must name the running guest and stop: %v\n%s", err, out)
	}
	for _, p := range []string{"opt/baryon/bin/bn", "etc/systemd/system/baryon.service", "etc/baryon/config.yaml", "var/lib/baryon"} {
		if !exists(t, dest, p) {
			t.Errorf("%s was removed although a guest was running", p)
		}
	}

	// a pid file whose process is gone is a stale file, not a running guest
	sleeper.Process.Kill()
	sleeper.Wait()
	if out, err := scriptWith(t, dest, env, "", "--uninstall", "--purge", "--yes"); err != nil {
		t.Fatalf("with no guest running the purge must go through: %v\n%s", err, out)
	}
	if exists(t, dest, "var/lib/baryon") {
		t.Error("the data was not purged")
	}
}
