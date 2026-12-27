package cloudinit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fakeBinary(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "baryon")
	if err := os.WriteFile(p, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallAgentWritesTheScriptAndLinksTheBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "seed")
	bin := fakeBinary(t)
	if err := InstallAgent(dir, bin); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, VendorData))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("vendor-data: %v %v", st, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, VendorData))
	for _, want := range []string{"#!/bin/sh", "blkid -L cidata", AgentFile, "/usr/local/bin/bn", "ExecStart=/usr/local/bin/bn agent", "systemctl enable --now baryon-agent.service"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if got, err := os.Readlink(filepath.Join(dir, AgentFile)); err != nil || got != bin {
		t.Errorf("link = %q, %v", got, err)
	}
	// Reading through the link works, which is what QEMU's vvfat does.
	if b, err := os.ReadFile(filepath.Join(dir, AgentFile)); err != nil || string(b) != "binary" {
		t.Errorf("through the link: %q, %v", b, err)
	}
}

func TestInstallAgentScriptIsValidShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	if err := InstallAgent(dir, fakeBinary(t)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(sh, "-n", filepath.Join(dir, VendorData)).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

func TestInstallAgentIsRepeatableAndFollowsABinaryThatMoved(t *testing.T) {
	dir := t.TempDir()
	first, second := fakeBinary(t), fakeBinary(t)
	for _, bin := range []string{first, first, second} {
		if err := InstallAgent(dir, bin); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.Readlink(filepath.Join(dir, AgentFile)); got != second {
		t.Errorf("link = %q, want %q", got, second)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("stray files in the seed: %v", entries)
	}
}

func TestInstallAgentRefusesWhatCannotWork(t *testing.T) {
	dir := t.TempDir()
	if err := InstallAgent(dir, "relative/baryon"); err == nil {
		t.Error("a relative path was accepted")
	}
	if err := InstallAgent(dir, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing binary was accepted")
	}
	if err := InstallAgent(dir, t.TempDir()); err == nil {
		t.Error("a directory was accepted")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a refused install left files: %v", entries)
	}
}

func TestRemoveAgent(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, UserData), []byte("keep"), 0o600)
	if err := RemoveAgent(dir); err != nil { // nothing to remove is fine
		t.Fatal(err)
	}
	if err := InstallAgent(dir, fakeBinary(t)); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAgent(dir); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != UserData {
		t.Errorf("left: %v", entries)
	}
}

func TestUseSearchDomainGoesAheadOfTheAgentAndStandsAlone(t *testing.T) {
	for _, agent := range []bool{false, true} {
		dir := t.TempDir()
		if agent {
			if err := InstallAgent(dir, fakeBinary(t)); err != nil {
				t.Fatal(err)
			}
		}
		if err := UseSearchDomain(dir); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, VendorData))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if !strings.HasPrefix(s, "#!/bin/sh\n") || strings.Count(s, "#!") != 1 || !strings.Contains(s, "UseDomains=yes") ||
			strings.Contains(s, "baryon-agent.service") != agent {
			t.Errorf("agent %v: vendor-data = %q", agent, s)
		}
		if sh, err := exec.LookPath("sh"); err == nil {
			if out, err := exec.Command(sh, "-n", filepath.Join(dir, VendorData)).CombinedOutput(); err != nil {
				t.Fatalf("sh -n: %v\n%s", err, out)
			}
		}
	}
}
