package cli

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPTY returns the two ends of a pseudo-terminal: what a terminal emulator holds (master)
// and what a program started in it sees as its terminal (slave).
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	// Not m.Fd(): that switches the descriptor to blocking mode, and then SetReadDeadline silently
	// does nothing, so a test waiting for output that never comes would hang instead of failing.
	rc, err := m.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	var ierr error
	if err := rc.Control(func(fd uintptr) {
		if ierr = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); ierr != nil {
			return
		}
		n, ierr = unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
	}); err != nil {
		t.Fatal(err)
	}
	if ierr != nil {
		t.Skipf("cannot set up the pty: %v", ierr)
	}
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("cannot open the pty slave: %v", err)
	}
	t.Cleanup(func() { m.Close(); s.Close() })
	return m, s
}

func TestMakeRawPassesEveryKeyAndRestoresTheTerminal(t *testing.T) {
	master, slave := openPTY(t)
	before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if before.Lflag&unix.ICANON == 0 || before.Lflag&unix.ECHO == 0 {
		t.Fatalf("a fresh terminal should be in line mode with echo, got lflag %#x", before.Lflag)
	}

	restore := makeRaw(slave)
	raw, _ := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if raw.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG|unix.IEXTEN) != 0 {
		t.Errorf("line mode, echo, signals or extensions still on: lflag %#x", raw.Lflag)
	}
	if raw.Iflag&(unix.ICRNL|unix.IXON) != 0 || raw.Oflag&unix.OPOST != 0 {
		t.Errorf("input or output translation still on: iflag %#x oflag %#x", raw.Iflag, raw.Oflag)
	}

	// A key typed in the terminal reaches the program at once, uninterpreted: Ctrl-C is a byte,
	// not a signal, and there is no waiting for Enter.
	if _, err := master.Write([]byte{0x03, 'x'}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	slave.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := slave.Read(buf); err != nil || n < 1 || buf[0] != 0x03 {
		t.Errorf("read %v (%d bytes), err %v: want Ctrl-C delivered immediately", buf[:n], n, err)
	}

	restore()
	after, _ := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if *after != *before {
		t.Errorf("the terminal was not restored:\nbefore %+v\nafter  %+v", *before, *after)
	}
}

func TestMakeRawLeavesNonTerminalsAlone(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "in")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	makeRaw(f)() // a file: no error, nothing to change
	makeRaw(strings.NewReader(""))()
}

// The whole command on a real terminal: keys typed there reach the guest, output comes back,
// Ctrl-] detaches, and the terminal is left as it was found.
func TestConsoleOnARealTerminal(t *testing.T) {
	sock, b := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13")
	master, slave := openPTY(t)
	before, _ := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)

	done := make(chan error, 1)
	go func() {
		root := NewRoot(Options{Stdin: slave, Stdout: slave, Stderr: &bytes.Buffer{}})
		root.SetArgs([]string{"--socket", sock, "console", "web1"})
		done <- root.ExecuteContext(context.Background())
	}()

	readMaster := func(want string) {
		t.Helper()
		var got strings.Builder
		buf := make([]byte, 512)
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(got.String(), want) {
			master.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, _ := master.Read(buf)
			got.Write(buf[:n])
			if time.Now().After(deadline) {
				t.Fatalf("terminal shows %q, want %q", got.String(), want)
			}
		}
	}
	readMaster("fake console history")
	master.Write([]byte("ls\x03")) // Ctrl-C must reach the guest as a key, not kill the command
	waitFor(t, func() bool { return strings.Contains(b.ConsoleInput(), "ls\x03") })
	readMaster("echo: ls")
	master.Write([]byte{0x1d})
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl-] did not detach")
	}
	after, _ := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if *after != *before {
		t.Errorf("the terminal was left in raw mode")
	}
}
