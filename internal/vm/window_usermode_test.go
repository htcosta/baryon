package vm

import (
	"os"
	"os/exec"
	"testing"
)

// When the daemon is the user, QEMU needs no change of credentials, and a user cannot make one anyway (setgroups is for root).
func TestRunAsLeavesTheCredentialsAloneForTheDaemonsOwnUser(t *testing.T) {
	m := &Manager{}
	own := &windowUser{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid()), groups: []uint32{4, 24, 27}, name: "me", home: "/home/me", rtDir: "/run/user/1000", display: "wayland-0"}
	cmd := exec.Command("true")
	if err := m.runAs(cmd, own); err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
		t.Errorf("a credential switch was asked for: %+v", cmd.SysProcAttr.Credential)
	}
	var sawDisplay bool
	for _, e := range cmd.Env {
		sawDisplay = sawDisplay || e == "WAYLAND_DISPLAY=wayland-0"
	}
	if !sawDisplay || len(cmd.Env) != 7 {
		t.Errorf("the environment is still cut down to what a window needs: %v", cmd.Env)
	}

	other := &windowUser{uid: uint32(os.Geteuid()) + 1, gid: 5, groups: []uint32{5}, name: "other", home: "/home/o", rtDir: "/run/user/1", display: "wayland-0"}
	cmd = exec.Command("true")
	if err := m.runAs(cmd, other); err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil || cmd.SysProcAttr.Credential.Uid != other.uid {
		t.Errorf("another user's VM must still run as that user: %+v", cmd.SysProcAttr)
	}
}
