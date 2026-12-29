package cloudinit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/htcosta/baryon/internal/fsutil"
)

// Names in the seed that belong to the agent install.
const (
	VendorData = "vendor-data"
	AgentFile  = "baryon-agent"
)

// agentScript installs the agent from the seed volume and runs it as a service. It is
// vendor-data, not user-data, so it runs next to whatever user-data the user gave instead
// of competing with it: user-data may be a cloud-config with its own runcmd, which a second
// cloud-config part would replace.
//
// cloud-init runs vendor scripts once per instance. A guest therefore keeps the agent it was
// first given; the protocol version in the request tells a stale one apart.
const agentScript = `#!/bin/sh
# Written by the baryon daemon: installs the baryon guest agent from the cloud-init volume.
set -eu
dev=$(blkid -L cidata 2>/dev/null || true)
[ -n "$dev" ] || dev=/dev/disk/by-label/cidata
mnt=$(mktemp -d)
trap 'umount "$mnt" 2>/dev/null || true; rmdir "$mnt" 2>/dev/null || true' EXIT
mount -o ro "$dev" "$mnt"
mkdir -p /usr/local/bin
install -m 0755 "$mnt/` + AgentFile + `" /usr/local/bin/bn.new
mv /usr/local/bin/bn.new /usr/local/bin/bn
if command -v restorecon >/dev/null 2>&1; then restorecon /usr/local/bin/bn || true; fi
cat > /etc/systemd/system/baryon-agent.service <<'UNIT'
[Unit]
Description=baryon guest agent
After=local-fs.target

[Service]
ExecStart=/usr/local/bin/bn agent
Restart=always
RestartSec=1

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now baryon-agent.service
`

// searchDomainScript has systemd-networkd use the search domain its DHCP server gives. It does not by default, and then
// a guest cannot find the other instances of its network by their names. Guests with NetworkManager already use it.
const searchDomainScript = `#!/bin/sh
if systemctl is-active --quiet systemd-networkd; then
    for f in /run/systemd/network/*.network /etc/systemd/network/*.network; do
        [ -e "$f" ] || continue
        mkdir -p "/etc/systemd/network/${f##*/}.d"
        printf '[DHCPv4]\nUseDomains=yes\n' > "/etc/systemd/network/${f##*/}.d/50-baryon.conf"
    done
    networkctl reload || true
fi
`

// UseSearchDomain adds searchDomainScript to the vendor-data of the seed in dir, ahead of what InstallAgent wrote there.
// Both of them and RemoveAgent are called afresh at every start.
func UseSearchDomain(dir string) error {
	path := filepath.Join(dir, VendorData)
	rest, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	script := searchDomainScript + strings.TrimPrefix(string(rest), "#!/bin/sh\n")
	return fsutil.WriteFileAtomic(path, []byte(script), 0o600)
}

// InstallAgent adds the agent to the seed in dir: the install script as vendor-data and a link
// to binary, which QEMU's vvfat follows when it presents the directory as a volume. binary must
// be an absolute path to a regular file, the baryon executable the guest runs as `bn agent`.
func InstallAgent(dir, binary string) error {
	if !filepath.IsAbs(binary) {
		return fmt.Errorf("agent binary %q must be an absolute path", binary)
	}
	if st, err := os.Stat(binary); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("agent binary %q is not a readable file", binary)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(dir, VendorData), []byte(agentScript), 0o600); err != nil {
		return err
	}
	link := filepath.Join(dir, AgentFile)
	if cur, err := os.Readlink(link); err == nil && cur == binary {
		return nil
	}
	tmp := link + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(binary, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// RemoveAgent takes the agent out of the seed, for an instance that no longer has one.
func RemoveAgent(dir string) error {
	var errs []error
	for _, f := range []string{VendorData, AgentFile} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
