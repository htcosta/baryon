package agent

import (
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// openPTY returns a pseudo-terminal pair. The master end is used with the file's own
// nonblocking I/O (never Fd()), so closing it wakes a reader blocked on it.
func openPTY(rows, cols uint16) (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	var n int
	var ierr error
	if err := control(master, func(fd int) {
		if ierr = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); ierr != nil { // unlock the slave
			return
		}
		n, ierr = unix.IoctlGetInt(fd, unix.TIOCGPTN)
	}); err != nil {
		master.Close()
		return nil, nil, err
	}
	if ierr != nil {
		master.Close()
		return nil, nil, fmt.Errorf("set up pty: %w", ierr)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("open pty slave: %w", err)
	}
	if rows > 0 && cols > 0 {
		_ = setWinsize(master, rows, cols)
	}
	return master, slave, nil
}

// setWinsize tells the terminal its size; the foreground program gets SIGWINCH.
func setWinsize(master *os.File, rows, cols uint16) error {
	var ierr error
	if err := control(master, func(fd int) {
		ierr = unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	}); err != nil {
		return err
	}
	return ierr
}

func control(f *os.File, fn func(fd int)) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	return rc.Control(func(fd uintptr) { fn(int(fd)) })
}
