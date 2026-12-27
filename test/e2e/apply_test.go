//go:build e2e

package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/vm"
)

func testApply(t *testing.T) {
	ensureImage(t, "debian-13")
	cleanup(t, "app-web", "app-db")
	web := `name: app-web
kind: container
image: ` + busybox + `
network: default
command: [sleep, "3600"]
`
	db := `name: app-db
image: debian-13
memory: 1GiB
state: stopped
`
	dir := scratch(t)
	all := write(t, filepath.Join(dir, "all.yaml"), web+"---\n"+db)

	contains(t, "apply --dry-run", bn(t, "apply", "--filename", all, "--dry-run"), "app-web", "would create")
	bnFail(t, "not found", "info", "app-web")

	contains(t, "apply --no-start", bn(t, "apply", "-f", all, "--no-start"), "app-web", "app-db")
	if s := info(t, "app-web").State; s != vm.StateStopped {
		t.Errorf("after apply --no-start app-web is %s", s)
	}
	// without a state in the manifest an instance keeps the one it has
	bn(t, "apply", "-f", all)
	if s := info(t, "app-web").State; s != vm.StateStopped {
		t.Errorf("app-web has no state in the manifest, yet apply left it %s", s)
	}
	running := write(t, filepath.Join(dir, "running.yaml"), web+"state: running\n---\n"+db)
	bn(t, "apply", "-f", running)
	if s := info(t, "app-web").State; s != vm.StateRunning {
		t.Errorf("after apply with state: running app-web is %s", s)
	}
	if s := info(t, "app-db").State; s != vm.StateStopped {
		t.Errorf("state: stopped was not kept: app-db is %s", s)
	}

	exported := write(t, filepath.Join(dir, "exported.yaml"), bn(t, "export", "app-web", "app-db"))
	for _, out := range []string{bn(t, "apply", "-f", exported, "--dry-run"), bn(t, "apply", "-f", exported)} {
		if strings.Count(out, "unchanged") != 2 {
			t.Errorf("applying what was exported changes something:\n%s", out)
		}
	}

	only := write(t, filepath.Join(dir, "web.yaml"), web)
	contains(t, "apply --prune --dry-run", bn(t, "apply", "-f", only, "--prune", "--dry-run"), "app-db", "would delete")
	info(t, "app-db")
	contains(t, "apply --prune", bn(t, "apply", "-f", only, "--prune"), "app-db", "deleted")
	bnFail(t, "not found", "info", "app-db")
	info(t, "app-web")
}
