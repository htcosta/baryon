package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/client"
)

const cliKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHeyKLWHP3cOBRUqtuhn0i3wg9cgZWrLcVbBmb25qQbT me@laptop"

func TestLaunchSendsTheCloudInitContents(t *testing.T) {
	sock, _ := daemon(t)
	dir := t.TempDir()
	ud, nc, keys := filepath.Join(dir, "user-data"), filepath.Join(dir, "net.yaml"), filepath.Join(dir, "keys.pub")
	os.WriteFile(ud, []byte("#cloud-config\npackages: [htop]\n"), 0o600)
	os.WriteFile(nc, []byte("version: 2\nethernets: {}\n"), 0o600)
	os.WriteFile(keys, []byte("# my keys\n"+cliKey+"\n\n"+strings.Replace(cliKey, "me@laptop", "me@desktop", 1)+"\n"), 0o600)

	r := cmd(t, sock, "launch", "web1", "--image", "debian-13", "--no-start",
		"--user-data", ud, "--network-config", nc, "--ssh-key", keys, "--ssh-key", cliKey+" literal")
	if r.err != nil {
		t.Fatal(r.err)
	}
	info, err := client.New(sock).Get(context.Background(), "web1")
	if err != nil {
		t.Fatal(err)
	}
	ci := info.CloudInit
	if ci == nil || ci.UserData != "#cloud-config\npackages: [htop]\n" || ci.NetworkConfig != "version: 2\nethernets: {}\n" {
		t.Fatalf("cloud_init = %+v", ci)
	}
	if len(ci.SSHKeys) != 3 || !strings.HasSuffix(ci.SSHKeys[1], "me@desktop") || !strings.HasSuffix(ci.SSHKeys[2], "literal") {
		t.Errorf("ssh keys = %q (a file contributes each key line, comments and blanks are skipped)", ci.SSHKeys)
	}
}

func TestASshKeyThatIsAMissingFileIsSaidSo(t *testing.T) {
	sock, _ := daemon(t)
	r := cmd(t, sock, "launch", "web1", "--image", "debian-13", "--no-start", "--ssh-key", "/nonexistent/id_ed25519.pub")
	if r.err == nil || !strings.Contains(r.err.Error(), "/nonexistent/id_ed25519.pub") || !strings.Contains(r.err.Error(), "no such file") || !strings.Contains(r.err.Error(), "ssh-keygen") {
		t.Errorf("error = %v", r.err)
	}
}

func TestLaunchWithoutCloudInitFlagsSendsNone(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--no-start")
	if info, _ := client.New(sock).Get(context.Background(), "web1"); info.CloudInit != nil {
		t.Errorf("cloud_init = %+v", info.CloudInit)
	}
}

func TestLaunchCloudInitErrors(t *testing.T) {
	sock, b := daemon(t)
	if r := cmd(t, sock, "launch", "web1", "--image", "debian-13", "--user-data", "/nonexistent/user-data"); r.err == nil || !strings.Contains(r.err.Error(), "--user-data") {
		t.Errorf("missing file: %v", r.err)
	}
	if r := cmd(t, sock, "launch", "web2", "--image", "debian-13", "--ssh-key", "not-a-key"); r.err == nil || !strings.Contains(r.err.Error(), "ssh_keys[0]") {
		t.Errorf("bad key: %v", r.err)
	}
	bad := filepath.Join(t.TempDir(), "bad")
	os.WriteFile(bad, []byte("#cloud-config\nusers: [default\n"), 0o600)
	if r := cmd(t, sock, "launch", "web3", "--image", "debian-13", "--user-data", bad); r.err == nil || !strings.Contains(r.err.Error(), "not valid YAML") {
		t.Errorf("bad yaml: %v", r.err)
	}
	for _, c := range b.CallsSnapshot() {
		if strings.HasPrefix(c, "Start") {
			t.Errorf("an invalid launch started something: %v", b.CallsSnapshot())
		}
	}
}
