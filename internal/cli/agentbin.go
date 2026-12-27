package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/htcosta/baryon/internal/fsutil"
)

// prepareAgentBinary returns the file guests are given as their agent: a copy of the running
// baryon executable under the storage directory. A copy, because the daemon's own file may be
// replaced by an upgrade while guests are being started from it, and because guests read it
// through QEMU for as long as their first boot lasts.
func prepareAgentBinary(storage string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(self, " (deleted)") { // Linux says so when the file was replaced under a running process
		return "", fmt.Errorf("%s was replaced while the daemon runs; restart the daemon", strings.TrimSuffix(self, " (deleted)"))
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", err
	}
	dir := filepath.Join(storage, "agent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, "baryon")
	if fsutil.SameContent(self, dst) {
		return dst, nil
	}
	if err := fsutil.CopyFileAtomic(dst, self, 0o755); err != nil {
		return "", fmt.Errorf("copy the agent binary: %w", err)
	}
	return dst, nil
}
