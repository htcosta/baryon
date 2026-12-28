//go:build e2e

package e2e

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/doctor"
)

// testCLI covers what needs no instance.
func testCLI(t *testing.T) {
	contains(t, "version", bn(t, "version"), "0.0.0-quarkos")
	contains(t, "version --long", bn(t, "version", "--long"), "0.0.0-quarkos", "go ")
	contains(t, "examples", bn(t, "examples"), "bn launch")

	contains(t, "config show", bn(t, "config", "show"), "storage:", "stop_timeout: 1m0s")
	contains(t, "config show --defaults", bn(t, "config", "show", "--defaults"), "daemon:", "baryon0")
	contains(t, "config validate", bn(t, "config", "validate"), "configuration is valid")
	bad := write(t, filepath.Join(scratch(t), "bad.yaml"), "daemon:\n  stop_timeout: 2h\nnosuchkey: 1\n")
	bnFail(t, "nosuchkey", "--config", bad, "config", "validate")

	var checks []doctor.Result
	out := bn(t, "doctor", "--json")
	if err := json.Unmarshal([]byte(out), &checks); err != nil || len(checks) == 0 {
		t.Fatalf("doctor --json: %v\n%s", err, out)
	}
	for _, c := range checks {
		t.Logf("doctor: %-6v %-18s %s", c.Level, c.Name, c.Detail)
		if c.Level == doctor.Fail {
			t.Errorf("doctor fails %s: %s (%s)", c.Name, c.Detail, c.Fix)
		}
	}
	bn(t, "doctor")
	contains(t, "status", bn(t, "status"), "running", "all checks pass")

	contains(t, "network list", bn(t, "network", "list"), "default", "baryon0", "up")
	contains(t, "network list -o json", bn(t, "network", "list", "-o", "json"), `"default"`, `10.87.0.`)
	contains(t, "network ls -o yaml", bn(t, "network", "ls", "--output", "yaml"), "default")

	if got := bn(t, "--color", "always", "status"); !strings.Contains(got, "\x1b[") {
		t.Errorf("--color always printed no colour: %q", got)
	}
	if got := bn(t, "--color=never", "status"); strings.Contains(got, "\x1b[") {
		t.Errorf("--color never printed colour: %q", got)
	}
	r := bnRun(t, stopTimeout, "", "--socket", "/nonexistent/baryon.sock", "status")
	contains(t, "status with a wrong --socket", r.stdout+r.stderr, "not running")
	if got := bn(t, "--storage", scratch(t), "image", "list", "-o", "json"); strings.TrimSpace(got) != "[]" {
		t.Errorf("an empty --storage lists images: %s", got)
	}
}
