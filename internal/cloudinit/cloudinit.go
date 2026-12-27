// Package cloudinit writes the NoCloud seed of an instance: the files cloud-init looks for on a
// volume labelled "cidata". QEMU presents the directory as that volume (see qemu.Spec.SeedDir).
package cloudinit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/instance"
)

// File names cloud-init's NoCloud datasource reads.
const (
	UserData      = "user-data"
	MetaData      = "meta-data"
	NetworkConfig = "network-config"
)

type metaData struct {
	InstanceID string   `yaml:"instance-id"`
	Hostname   string   `yaml:"local-hostname"`
	PublicKeys []string `yaml:"public-keys,omitempty"`
}

// InstanceID is what tells cloud-init whether it has seen this guest before: it runs its
// first-boot modules once per id. It stays the same for the life of the instance, so a restart
// does not re-run them, and a new instance reusing a name does not inherit the old one's state.
func InstanceID(name string, created time.Time) string {
	return fmt.Sprintf("%s-%d", name, created.Unix())
}

// Write fills dir with the seed for an instance. ci may be nil: the guest still gets its
// hostname and a stable instance id. The files may hold secrets (passwords in user-data), so the
// directory and files are private to the daemon's user.
func Write(dir, name string, created time.Time, ci *instance.CloudInit) error {
	if ci == nil {
		ci = &instance.CloudInit{}
	}
	meta, err := yaml.Marshal(metaData{InstanceID: InstanceID(name, created), Hostname: name, PublicKeys: ci.SSHKeys})
	if err != nil {
		return err
	}
	userData := ci.UserData
	if userData == "" {
		userData = "#cloud-config\n{}\n" // cloud-init insists on a user-data file
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	files := map[string][]byte{MetaData: meta, UserData: []byte(userData)}
	if ci.NetworkConfig != "" {
		files[NetworkConfig] = []byte(ci.NetworkConfig)
	}
	var errs []error
	for name, data := range files {
		errs = append(errs, fsutil.WriteFileAtomic(filepath.Join(dir, name), data, 0o600))
	}
	if ci.NetworkConfig == "" { // a network-config from an earlier spec must not linger
		if err := os.Remove(filepath.Join(dir, NetworkConfig)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
