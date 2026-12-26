package vm

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const tpmSocketWait = 5 * time.Second

// startTPM starts the software TPM of an instance, which QEMU then connects to. Its state lives in the instance's
// directory so the TPM (its keys, its NVRAM, Windows' BitLocker keys sealed to it) is the same at every boot. swtpm
// is told to terminate when QEMU disconnects, so it goes with the guest; the daemon also stops it when it sees QEMU
// exit, for a QEMU that never connected. It returns swtpm's pid and the control socket for QEMU's chardev.
func (m *Manager) startTPM(name, dir, runDir string) (pid int, sock string, err error) {
	bin, err := exec.LookPath(m.cfg.SwtpmBin)
	if err != nil {
		return 0, "", fmt.Errorf("start %s: it has a TPM, which needs swtpm (%q was not found): install swtpm, or name it in qemu.swtpm", name, m.cfg.SwtpmBin)
	}
	state := filepath.Join(dir, "tpm")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return 0, "", err
	}
	sock = filepath.Join(runDir, "swtpm.sock")
	logf, err := os.OpenFile(filepath.Join(dir, "swtpm.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, "", err
	}
	defer logf.Close()
	cmd := exec.Command(bin, "socket", "--tpm2", "--terminate",
		"--tpmstate", "dir="+state,
		"--ctrl", "type=unixio,path="+sock)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // a ^C to the daemon must not reach it, as for QEMU
	if err := cmd.Start(); err != nil {
		return 0, "", fmt.Errorf("start the TPM of %s: %w", name, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }() // reaps it whenever it ends
	deadline := time.Now().Add(tpmSocketWait)
	for {
		if _, err := os.Stat(sock); err == nil {
			return cmd.Process.Pid, sock, nil
		}
		select {
		case err := <-exited:
			return 0, "", fmt.Errorf("start the TPM of %s: swtpm exited at once (%v)\n%s", name, err, logTail(logf.Name()))
		case <-time.After(30 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
			return 0, "", errors.New("the TPM's control socket did not appear")
		}
	}
}

// stopTPM makes sure the software TPM of the instance whose directory is dir is gone. swtpm ends by itself when QEMU
// disconnects, and the pid kept for it (in the run state too, across a daemon restart) may be another process's by the
// time this runs, so it is killed only when /proc says its command line names this instance's TPM state directory. The
// program may have any name (qemu.swtpm), so the state directory is what identifies it.
func stopTPM(pid int, dir string) {
	if pid > 1 && isTPMOf(pid, dir) {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// isTPMOf reports whether the process was started with the TPM state of the instance in dir (swtpm's --tpmstate dir=...).
func isTPMOf(pid int, dir string) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return false
	}
	return strings.Contains(string(b), "dir="+filepath.Join(dir, "tpm"))
}
