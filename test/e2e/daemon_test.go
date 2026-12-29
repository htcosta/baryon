//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/vm"
)

func restartDaemon(t *testing.T) {
	t.Helper()
	sh(t, "systemctl", "--user", "restart", "baryon.service")
	eventually(t, 2*time.Minute, "the daemon answers", func() error {
		if r := bnRun(t, time.Minute, "", "status"); !strings.Contains(r.stdout, "running") {
			return errText(r.String())
		}
		return nil
	})
}

func wantState(t *testing.T, name string, want vm.State) {
	t.Helper()
	eventually(t, 2*time.Minute, name+" is "+string(want), func() error {
		if s := info(t, name).State; s != want {
			return errText("it is " + string(s))
		}
		return nil
	})
}

func testDaemon(t *testing.T) {
	ensureImage(t, "debian-13")
	cleanup(t, "auto", "manual", "kept", "keptctr")

	bn(t, "launch", "auto", "--image", "debian-13", "--autostart", "--agent")
	bn(t, "launch", "manual", "--image", "debian-13", "--agent")
	waitAgent(t, "auto")
	waitAgent(t, "manual")

	// By default the daemon stops its guests when it stops, and starts the autostart ones when it starts.
	restartDaemon(t)
	wantState(t, "auto", vm.StateRunning)
	wantState(t, "manual", vm.StateStopped)
	bn(t, "stop", "--force", "auto")

	// With keep_instances the next daemon takes over the guests that are running.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".config/baryon/config.yaml")
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		write(t, path, string(old))
		restartDaemon(t)
	})
	write(t, path, strings.Replace(string(old), "daemon:\n", "daemon:\n  keep_instances: true\n", 1))
	restartDaemon(t)

	bn(t, "launch", "kept", "--image", "debian-13", "--agent")
	bn(t, "launch", "keptctr", "--container", "--image", busybox, "--network", "default", "--publish", "8083:80", "--",
		"sh", "-c", "mkdir -p /www && echo kept > /www/name && exec httpd -f -p 80 -h /www")
	waitAgent(t, "kept")
	pid, boot := info(t, "kept").PID, guest(t, "kept", "cat /proc/sys/kernel/random/boot_id")
	restartDaemon(t)
	wantState(t, "kept", vm.StateRunning)
	wantState(t, "keptctr", vm.StateRunning)
	if got := info(t, "kept").PID; got != pid {
		t.Errorf("the guest's QEMU was %d before the restart and is %d after", pid, got)
	}
	if got := guest(t, "kept", "cat /proc/sys/kernel/random/boot_id"); got != boot {
		t.Error("the guest was rebooted by the daemon restart")
	}
	guestEventually(t, time.Minute, "kept", "ping -c1 -W2 keptctr")
	httpGet(t, "http://127.0.0.1:8083/name")
}
