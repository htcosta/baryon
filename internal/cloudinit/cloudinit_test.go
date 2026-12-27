package cloudinit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/instance"
)

var created = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHeyKLWHP3cOBRUqtuhn0i3wg9cgZWrLcVbBmb25qQbT me@laptop"

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWriteSeedsHostnameKeysAndUserData(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "seed")
	ci := &instance.CloudInit{UserData: "#cloud-config\npackages: [htop]\n", SSHKeys: []string{key}, NetworkConfig: "version: 2\nethernets: {}\n"}
	if err := Write(dir, "web1", created, ci); err != nil {
		t.Fatal(err)
	}

	var meta map[string]any
	if err := yaml.Unmarshal([]byte(read(t, dir, MetaData)), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["instance-id"] != InstanceID("web1", created) || meta["local-hostname"] != "web1" {
		t.Errorf("meta-data = %v", meta)
	}
	if keys, _ := meta["public-keys"].([]any); len(keys) != 1 || keys[0] != key {
		t.Errorf("public-keys = %v", meta["public-keys"])
	}
	if got := read(t, dir, UserData); got != ci.UserData {
		t.Errorf("user-data is changed: %q", got)
	}
	if got := read(t, dir, NetworkConfig); got != ci.NetworkConfig {
		t.Errorf("network-config = %q", got)
	}
}

func TestWriteWithoutConfigStillGivesAValidSeed(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, "web1", created, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dir, UserData); !strings.HasPrefix(got, "#cloud-config") {
		t.Errorf("user-data = %q, cloud-init needs a header", got)
	}
	if _, err := os.Stat(filepath.Join(dir, NetworkConfig)); err == nil {
		t.Error("network-config written without being asked for")
	}
	if strings.Contains(read(t, dir, MetaData), "public-keys") {
		t.Error("empty public-keys written")
	}
}

func TestFilesArePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "seed")
	if err := Write(dir, "web1", created, &instance.CloudInit{UserData: "#cloud-config\npassword: secret\n"}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v", fi.Mode().Perm())
	}
	for _, f := range []string{UserData, MetaData} {
		if fi, _ := os.Stat(filepath.Join(dir, f)); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v", f, fi.Mode().Perm())
		}
	}
}

func TestRewriteReplacesAndDropsWhatIsNoLongerSet(t *testing.T) {
	dir := t.TempDir()
	Write(dir, "web1", created, &instance.CloudInit{UserData: "#cloud-config\na: 1\n", NetworkConfig: "version: 2\n"})
	if err := Write(dir, "web1", created, &instance.CloudInit{UserData: "#cloud-config\na: 2\n"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dir, UserData); !strings.Contains(got, "a: 2") {
		t.Errorf("user-data = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, NetworkConfig)); err == nil {
		t.Error("network-config from the earlier spec lingers")
	}
}

func TestInstanceIDIsStableAndNotReusedByAReplacement(t *testing.T) {
	if InstanceID("web1", created) != InstanceID("web1", created) { //nolint:staticcheck // the same call twice is the test
		t.Error("not stable")
	}
	if InstanceID("web1", created) == InstanceID("web1", created.Add(time.Hour)) {
		t.Error("a new instance with the same name must get a new id")
	}
}

func TestSpecValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		ci   instance.CloudInit
		want string // empty: valid
	}{
		"fine":          {instance.CloudInit{UserData: "#cloud-config\nusers: [default]\n", SSHKeys: []string{key}}, ""},
		"script":        {instance.CloudInit{UserData: "#!/bin/sh\necho hi\n"}, ""},
		"bad yaml":      {instance.CloudInit{UserData: "#cloud-config\nusers: [default\n"}, "user_data is not valid YAML"},
		"bad network":   {instance.CloudInit{NetworkConfig: "version: [2\n"}, "network_config is not valid YAML"},
		"empty network": {instance.CloudInit{NetworkConfig: "# nothing\n"}, "network_config is empty"},
		"bad key":       {instance.CloudInit{SSHKeys: []string{"not a key"}}, "ssh_keys[0]"},
		"two keys":      {instance.CloudInit{SSHKeys: []string{key + "\n" + key}}, "ssh_keys[0]"},
		"nul":           {instance.CloudInit{UserData: "#!/bin/sh\x00"}, "NUL"},
		"too big":       {instance.CloudInit{UserData: strings.Repeat("a", instance.MaxCloudInitData+1)}, "limit"},
	} {
		err := tc.ci.Validate()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
