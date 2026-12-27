package fsutil

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// LockedError says that another process holds the lock. Holder is its pid when the lock file records one, else 0.
type LockedError struct {
	Path   string
	Holder int
}

func (e *LockedError) Error() string {
	if e.Holder > 0 {
		return fmt.Sprintf("%s is locked by process %d", e.Path, e.Holder)
	}
	return e.Path + " is locked by another process"
}

// Lock takes an exclusive lock on the file at path, creating it (mode 0600) when needed, without waiting. It returns
// at once with a *LockedError when another process holds it. The lock belongs to the process and ends with it, even
// when it crashes: a leftover file locks nothing. The pid of the holder is written into the file for the message of
// whoever comes next. release gives the lock up.
func Lock(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			b := make([]byte, 32)
			n, _ := f.Read(b)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(b[:n])))
			return nil, &LockedError{Path: path, Holder: pid}
		}
		return nil, err
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
