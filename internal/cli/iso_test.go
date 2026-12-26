package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestISOAttachAndEject(t *testing.T) {
	sock, b := daemon(t)
	must(t, sock, "launch", "web1", "--image", "debian-13")
	dir := t.TempDir()
	iso := filepath.Join(dir, "tools.iso")
	os.WriteFile(iso, []byte("iso"), 0o600)
	wd, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(wd)

	// A relative path is made absolute here: the daemon runs somewhere else.
	if out := must(t, sock, "iso", "attach", "web1", "tools.iso"); out != "web1: ISO attached ("+iso+")\n" {
		t.Fatalf("out = %q", out)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "AttachISO web1 "+iso {
		t.Errorf("calls = %v", calls)
	}
	if info := must(t, sock, "info", "web1"); !strings.Contains(info, "media: "+iso) {
		t.Errorf("info:\n%s", info)
	}
	if out := must(t, sock, "iso", "eject", "web1"); out != "web1: ISO ejected\n" {
		t.Fatalf("out = %q", out)
	}
	if info := must(t, sock, "info", "web1"); strings.Contains(info, "media:") {
		t.Errorf("info:\n%s", info)
	}
}

func TestISOErrors(t *testing.T) {
	sock, _ := daemon(t)
	must(t, sock, "launch", "web1", "--image", "debian-13")
	must(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"eject nothing": {[]string{"iso", "eject", "web1"}, "no ISO attached"},
		"unknown":       {[]string{"iso", "attach", "nope", "/x.iso"}, "nope"},
		"container":     {[]string{"iso", "attach", "c1", "/x.iso"}, "no CD-ROM drive"},
		"no arguments":  {[]string{"iso", "attach"}, "accepts 2 arg"},
		"eject unknown": {[]string{"iso", "eject", "nope"}, "nope"},
	} {
		if r := cmd(t, sock, tc.args...); r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
			t.Errorf("%s: %v", name, r.err)
		}
	}
}
