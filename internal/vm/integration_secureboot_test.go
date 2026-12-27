//go:build integration

package vm

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/qemu"
)

const sbLoop = "#cloud-config\nruncmd:\n  - [ sh, -c, \"(while :; do echo BARYONSB sb=$(od -An -tx1 -j4 -N1 /sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c 2>/dev/null | tr -d ' ') tpm=$(cat /sys/class/tpm/tpm0/tpm_version_major 2>/dev/null) BARYONSBEND; sleep 4; done) > /dev/console 2>&1 &\" ]\n"

// TestRealSecureBootAndTPMInAGuest boots Debian with Secure Boot enforced and a TPM, and has the guest say what it sees:
// its firmware's SecureBoot variable is 1 and /sys/class/tpm/tpm0 is a TPM 2.0. BARYON_OVMF_DIR holds Debian's OVMF files
// (OVMF_CODE_4M.secboot.fd, OVMF_VARS_4M.fd, OVMF_VARS_4M.ms.fd) and BARYON_SWTPM is a swtpm.
func TestRealSecureBootAndTPMInAGuest(t *testing.T) {
	m, storage := realManager(t)
	dir := needEnv(t, "BARYON_OVMF_DIR")
	m.cfg.Firmware = qemu.Firmware{Code: filepath.Join(dir, "OVMF_CODE_4M.secboot.fd"), Vars: filepath.Join(dir, "OVMF_VARS_4M.fd"), SecureVars: filepath.Join(dir, "OVMF_VARS_4M.ms.fd")}
	m.cfg.SwtpmBin = needEnv(t, "BARYON_SWTPM")
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "sb1", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 1, Memory: 1 * instance.GiB,
		SecureBoot: true, TPM: true, CloudInit: &instance.CloudInit{UserData: sbLoop}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	out := consoleUntil(t, m, "sb1", "BARYONSBEND", 14*time.Minute)
	line := lastMatch(out, "BARYONSB sb=")
	t.Logf("the guest says: %s", line)
	if !strings.Contains(line, "sb=01") {
		t.Errorf("Secure Boot is not enforced in the guest: %q", line)
	}
	if !strings.Contains(line, "tpm=2") {
		t.Errorf("the guest has no TPM 2.0: %q", line)
	}
	// The TPM is the same TPM at the next boot: its state is in the instance directory.
	if _, err := m.Stop(ctx, "sb1", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "sb1"); err != nil {
		t.Fatalf("second start: %v", err)
	}
}

func lastMatch(s, marker string) string {
	i := strings.LastIndex(s, marker)
	if i < 0 {
		return ""
	}
	line, _, _ := strings.Cut(s[i:], "\n")
	return strings.TrimSpace(line)
}
