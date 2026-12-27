package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/htcosta/baryon/internal/caller"
	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/instance"
)

// A VM with a window (display: window) is QEMU drawing its own window in the desktop session of the user who made the VM, so its
// QEMU runs as that user and not as root: a root process has no business talking to a person's compositor, and a guest that
// escapes QEMU then has that user's rights and not the host's. What QEMU needs of the host is handed to it in this file: its files,
// its network taps and its sockets are made the user's, and its environment is cut down to what a window needs. What the user may
// not read, their QEMU cannot read either, so a disk attached by path is opened with the user's own rights.

// windowUser is who a window VM's QEMU runs as.
type windowUser struct {
	uid, gid uint32
	groups   []uint32 // the user's supplementary groups: kvm, baryon and the like
	name     string
	home     string
	rtDir    string // /run/user/UID
	display  string // the name of the Wayland socket in it, for WAYLAND_DISPLAY
}

// ownerOf is who is asking, for a VM that gets a window: the user at the other end of the socket. A caller that is not known, or is
// root, has no desktop session to open a window in.
func ownerOf(ctx context.Context) (caller.Identity, error) {
	id, ok := caller.From(ctx)
	if !ok || id.UID == 0 {
		return caller.Identity{}, fmt.Errorf("%w: a VM with a window belongs to the user who creates it, and root has no desktop session: run baryon as your own user, not with sudo", ErrInvalid)
	}
	return id, nil
}

func (m *Manager) userRuntimeRoot() string {
	if m.cfg.UserRuntimeRoot != "" {
		return m.cfg.UserRuntimeRoot
	}
	return "/run/user"
}

// windowUser resolves the owner of a window VM and finds their desktop session. It fails, saying what is missing, when the user
// is not logged in to a Wayland desktop: a window VM cannot start without one.
func (m *Manager) windowUser(inst *instance.Instance) (*windowUser, error) {
	u, err := user.LookupId(strconv.FormatUint(uint64(inst.OwnerUID), 10))
	if err != nil {
		return nil, fmt.Errorf("%w: the owner of %s (uid %d) is not a user of this host: %v", ErrInvalid, inst.Name, inst.OwnerUID, err)
	}
	w := &windowUser{uid: inst.OwnerUID, gid: inst.OwnerGID, name: u.Username, home: u.HomeDir}
	if ids, err := u.GroupIds(); err == nil {
		for _, g := range ids {
			if n, err := strconv.ParseUint(g, 10, 32); err == nil {
				w.groups = append(w.groups, uint32(n))
			}
		}
	}
	w.rtDir = filepath.Join(m.userRuntimeRoot(), strconv.FormatUint(uint64(w.uid), 10))
	ents, _ := os.ReadDir(w.rtDir)
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, "wayland-") || strings.HasSuffix(n, ".lock") {
			continue
		}
		if fi, err := os.Stat(filepath.Join(w.rtDir, n)); err == nil && fi.Mode()&fs.ModeSocket != 0 {
			w.display = n
			break
		}
	}
	if w.display == "" {
		return nil, fmt.Errorf("%w: %s's desktop session was not found (no Wayland socket in %s): log in to the desktop first, "+
			"a VM with a window cannot start without one", ErrInvalid, w.name, w.rtDir)
	}
	return w, nil
}

// env is all that QEMU's environment holds: where to find the window system and nothing of the daemon's own.
func (w *windowUser) env() []string {
	return []string{
		"HOME=" + w.home, "USER=" + w.name, "LOGNAME=" + w.name,
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"XDG_RUNTIME_DIR=" + w.rtDir, "WAYLAND_DISPLAY=" + w.display, "GDK_BACKEND=wayland",
	}
}

// runAs makes cmd run as the user, with their groups.
func (m *Manager) runAs(cmd *exec.Cmd, w *windowUser) error {
	if m.testRunAs != nil {
		return m.testRunAs(cmd, w)
	}
	cmd.Env = w.env()
	if w.uid == uint32(os.Geteuid()) {
		return nil // the daemon is the user (docs/user-mode.md): QEMU already is who it should be, and a user cannot setgroups anyway
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: w.uid, Gid: w.gid, Groups: w.groups}
	return nil
}

func (m *Manager) lchown() func(string, int, int) error {
	if m.testLchown != nil {
		return m.testLchown
	}
	return os.Lchown
}

// giveTo makes everything below root the user's. Symbolic links are not followed (only the link itself is changed): the
// directory is the daemon's, and a link in it must not make the daemon hand over a file elsewhere.
func giveTo(w *windowUser, root string, lchown func(path string, uid, gid int) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // gone while walking (a socket that closed)
			}
			return err
		}
		if err := lchown(path, int(w.uid), int(w.gid)); err != nil {
			return fmt.Errorf("give %s to %s: %w", path, w.name, err)
		}
		return nil
	})
}

// ownTap makes a tap the owner's if the instance is a window VM, so that its QEMU may open it without any privilege.
func (m *Manager) ownTap(name, tap string) error {
	if tap == "" || m.cfg.SetTapOwner == nil {
		return nil
	}
	inst, err := m.store.Get(name)
	if err != nil || inst.Display != instance.DisplayWindow {
		return nil
	}
	if err := m.cfg.SetTapOwner(tap, inst.OwnerUID, inst.OwnerGID); err != nil {
		return fmt.Errorf("let %s open the network interface %s: %w", name, tap, err)
	}
	return nil
}

// agentCopy puts a copy of the agent binary in the instance's own directory and returns its path: the one the daemon keeps with its
// own files is not readable by the user whose QEMU presents it to the guest.
func agentCopy(dir, agentBin string) (string, error) {
	dst := filepath.Join(dir, "baryon-agent")
	if err := fsutil.CopyFileAtomic(dst, agentBin, 0o755); err != nil {
		return "", fmt.Errorf("copy the agent for the window VM: %w", err)
	}
	return dst, nil
}
