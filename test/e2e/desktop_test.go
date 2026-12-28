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

const headless = "-E WLR_BACKENDS=headless -E WLR_LIBINPUT_NO_DEVICES=1 -E WLR_RENDERER=pixman"

// hostDesktop starts a Wayland session without a screen for this user and returns its socket name.
func hostDesktop(t *testing.T) string {
	t.Helper()
	conf := write(t, filepath.Join(scratch(t), "sway.conf"), "# headless\n")
	args := append([]string{"--user", "--unit=e2e-sway", "--collect"}, strings.Fields(headless)...)
	sh(t, "systemd-run", append(args, "sway", "-c", conf)...)
	t.Cleanup(func() { run(t, time.Minute, "", "systemctl", "--user", "stop", "e2e-sway.service") })
	var socket string
	eventually(t, time.Minute, "a Wayland socket", func() error {
		found, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "wayland-[0-9]"))
		if len(found) == 0 {
			return errText("none")
		}
		socket = filepath.Base(found[0])
		return nil
	})
	return socket
}

// copyOnHost puts text on this machine's clipboard. wl-copy stays behind to serve it, so it gets no pipe of ours.
func copyOnHost(t *testing.T, text string) {
	t.Helper()
	sh(t, "sh", "-c", `printf %s "$1" | wl-copy >/dev/null 2>&1`, "sh", text)
}

func testDesktop(t *testing.T) {
	ensureImage(t, "debian-13")
	t.Setenv("WAYLAND_DISPLAY", hostDesktop(t))

	t.Run("window", func(t *testing.T) {
		cleanup(t, "win")
		bn(t, "launch", "win", "--image", "debian-13", "--window")
		time.Sleep(20 * time.Second) // a QEMU that cannot open its window is gone by now
		if s := info(t, "win").State; s != vm.StateRunning {
			t.Fatalf("a VM with a window is %s: %s", s, bn(t, "logs", "--tail", "20", "win"))
		}
		contains(t, "the QEMU command", sh(t, "pgrep", "-af", "qemu-system.*win"), "-display gtk")
	})

	t.Run("clipboard", func(t *testing.T) {
		cleanup(t, "desk")
		// the cloud image has no user bus without dbus-user-session, and systemd-run --user needs one
		userData := write(t, filepath.Join(scratch(t), "user-data"), "#cloud-config\npackage_update: true\npackages: [dbus-user-session, sway, wl-clipboard]\n")
		bn(t, "launch", "desk", "--image", "debian-13", "--cpus", "2", "--memory", "2GiB", "--agent", "--user-data", userData)
		waitAgent(t, "desk")
		guest(t, "desk", "loginctl enable-linger debian && echo '# headless' > /etc/e2e-sway.conf")
		asDebian := func(script string) string {
			t.Helper()
			return bn(t, "exec", "-u", "debian", "desk", "sh", "-c",
				"export XDG_RUNTIME_DIR=/run/user/$(id -u); "+script)
		}
		guestEventually(t, time.Minute, "desk", "test -S /run/user/$(id -u debian)/bus")
		asDebian("systemd-run --user --collect " + headless + " sway -c /etc/e2e-sway.conf")
		guestEventually(t, time.Minute, "desk", "test -S /run/user/$(id -u debian)/wayland-1")
		runtimeDir := "/run/user/" + strings.TrimSpace(asDebian("id -u"))

		copyOnHost(t, "from the host")
		bn(t, "clipboard", "send", "desk")
		if got := asDebian("WAYLAND_DISPLAY=wayland-1 wl-paste --no-newline"); got != "from the host" {
			t.Errorf("clipboard send: the guest has %q", got)
		}
		copyOnHost(t, "with flags")
		bn(t, "clipboard", "send", "--user", "debian", "--runtime-dir", runtimeDir, "desk")
		if got := asDebian("WAYLAND_DISPLAY=wayland-1 wl-paste --no-newline"); got != "with flags" {
			t.Errorf("clipboard send --user --runtime-dir: the guest has %q", got)
		}

		asDebian(`printf %s "from the guest" | WAYLAND_DISPLAY=wayland-1 wl-copy >/dev/null 2>&1`)
		if got := bn(t, "clipboard", "get", "--stdout", "desk"); got != "from the guest" {
			t.Errorf("clipboard get --stdout: %q", got)
		}
		bn(t, "clipboard", "get", "-u", "debian", "--runtime-dir", runtimeDir, "desk")
		if got := sh(t, "wl-paste", "--no-newline"); got != "from the guest" {
			t.Errorf("clipboard get: the host has %q", got)
		}
	})
}
