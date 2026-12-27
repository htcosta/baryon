package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/htcosta/baryon/internal/fsutil"
)

// lockDaemon takes the lock that makes the daemon the only one of its runtime directory, and says who has it if not.
func lockDaemon(runtimeDir string) (release func(), err error) {
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		return nil, err
	}
	release, err = fsutil.Lock(filepath.Join(runtimeDir, "baryon.lock"))
	var locked *fsutil.LockedError
	if errors.As(err, &locked) {
		who := "another process"
		if locked.Holder > 0 {
			who = fmt.Sprintf("process %d", locked.Holder)
		}
		return nil, fmt.Errorf("another baryon daemon is already running (%s holds %s): stop it first, e.g. systemctl stop baryon", who, locked.Path)
	}
	return release, err
}
