package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/instance"
)

func writeManifest(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "vms.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const webAndDB = `name: web1
image: debian-13
cpus: 2
memory: 2GiB
---
name: db1
image: debian-13
memory: 4GiB
state: stopped
`

func applied(t *testing.T, sock string, args ...string) string {
	t.Helper()
	r := cmd(t, sock, append([]string{"apply"}, args...)...)
	if r.err != nil {
		t.Fatalf("apply %v: %v\n%s%s", args, r.err, r.out, r.errOut)
	}
	return r.out
}

func TestApplyCreatesStartsAndIsIdempotent(t *testing.T) {
	sock, _ := daemon(t)
	f := writeManifest(t, webAndDB)

	if out := applied(t, sock, "-f", f); out != "web1: create, start\ndb1: create\n" {
		t.Fatalf("first apply:\n%s", out)
	}
	c := client.New(sock)
	web, _ := c.Get(context.Background(), "web1")
	db, _ := c.Get(context.Background(), "db1")
	if web.State != "running" || web.CPUs != 2 || db.State != "stopped" {
		t.Errorf("web %s cpus %d, db %s (state: stopped keeps a new instance down)", web.State, web.CPUs, db.State)
	}
	if out := applied(t, sock, "-f", f); out != "web1: unchanged\ndb1: unchanged\n" {
		t.Errorf("second apply:\n%s", out)
	}
}

func TestApplyUpdatesAndSaysWhenARestartIsNeeded(t *testing.T) {
	sock, _ := daemon(t)
	f := writeManifest(t, webAndDB)
	applied(t, sock, "-f", f)

	changed := strings.Replace(strings.Replace(webAndDB, "cpus: 2", "cpus: 4", 1), "memory: 4GiB", "memory: 8GiB", 1)
	out := applied(t, sock, "-f", writeManifest(t, changed))
	if out != "web1: update cpus (restart to apply)\ndb1: update memory\n" {
		t.Errorf("out = %q", out)
	}
	if got, _ := client.New(sock).Get(context.Background(), "db1"); got.Memory.String() != "8GiB" {
		t.Errorf("db1 memory = %s", got.Memory)
	}
}

func TestApplyDryRunChangesNothing(t *testing.T) {
	sock, b := daemon(t)
	f := writeManifest(t, webAndDB)
	if out := applied(t, sock, "-f", f, "--dry-run"); out != "web1: would create, would start\ndb1: would create\n" {
		t.Errorf("dry run of new:\n%s", out)
	}
	for _, c := range b.CallsSnapshot() {
		if strings.HasPrefix(c, "Create") || strings.HasPrefix(c, "Start") {
			t.Errorf("dry run called %q", c)
		}
	}

	applied(t, sock, "-f", f)
	changed := strings.Replace(webAndDB, "cpus: 2", "cpus: 4", 1)
	if out := applied(t, sock, "-f", writeManifest(t, changed), "--dry-run"); out != "web1: would update cpus (restart to apply)\ndb1: unchanged\n" {
		t.Errorf("dry run of update:\n%s", out)
	}
	if got, _ := client.New(sock).Get(context.Background(), "web1"); got.CPUs != 2 {
		t.Errorf("dry run changed cpus to %d", got.CPUs)
	}
}

func TestApplyReconcilesState(t *testing.T) {
	sock, _ := daemon(t)
	applied(t, sock, "-f", writeManifest(t, webAndDB))
	flipped := "name: web1\nimage: debian-13\ncpus: 2\nmemory: 2GiB\nstate: stopped\n---\nname: db1\nimage: debian-13\nmemory: 4GiB\nstate: running\n"
	out := applied(t, sock, "-f", writeManifest(t, flipped))
	if out != "web1: stop\ndb1: start\n" {
		t.Errorf("out = %q", out)
	}
	c := client.New(sock)
	web, _ := c.Get(context.Background(), "web1")
	db, _ := c.Get(context.Background(), "db1")
	if web.State != "stopped" || db.State != "running" {
		t.Errorf("web %s, db %s", web.State, db.State)
	}
}

func TestApplyNoStart(t *testing.T) {
	sock, _ := daemon(t)
	if out := applied(t, sock, "-f", writeManifest(t, "name: web1\nimage: debian-13\n"), "--no-start"); out != "web1: create\n" {
		t.Errorf("out = %q", out)
	}
}

func TestApplyOneFailureDoesNotStopTheOthers(t *testing.T) {
	sock, _ := daemon(t)
	applied(t, sock, "-f", writeManifest(t, "name: web1\nimage: debian-13\n"))
	r := cmd(t, sock, "apply", "-f", writeManifest(t, "name: web1\nimage: debian-12\n---\nname: web2\nimage: debian-13\n"))
	if r.err == nil || !strings.Contains(r.err.Error(), "1 of 2 instances failed") {
		t.Fatalf("err = %v", r.err)
	}
	if !strings.Contains(r.errOut, "web1:") || !strings.Contains(r.errOut, "delete and recreate") || r.out != "web2: create, start\n" {
		t.Errorf("out = %q, stderr = %q", r.out, r.errOut)
	}
}

func TestApplyAManifestErrorAppliesNothing(t *testing.T) {
	sock, b := daemon(t)
	r := cmd(t, sock, "apply", "-f", writeManifest(t, "name: web1\nimage: debian-13\n---\nname: web2\nimage: debian-13\ncpu: 2\n"))
	if r.err == nil || !strings.Contains(r.err.Error(), "document 2") {
		t.Errorf("err = %v", r.err)
	}
	if calls := b.CallsSnapshot(); len(calls) != 0 {
		t.Errorf("calls = %v: the valid half must not be applied", calls)
	}
}

func TestApplyFromStdinAndWithoutFiles(t *testing.T) {
	sock, _ := daemon(t)
	r := runCtx(t, context.Background(), Options{Stdin: strings.NewReader("name: web1\nimage: debian-13\n")}, "--socket", sock, "apply", "-f", "-")
	if r.err != nil || r.out != "web1: create, start\n" {
		t.Errorf("stdin: %q, %v", r.out, r.err)
	}
	if r := cmd(t, sock, "apply"); r.err == nil || !strings.Contains(r.err.Error(), "no manifest") {
		t.Errorf("no -f: %v", r.err)
	}
}

func TestExportProducesAManifestApplyAccepts(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--cpus", "2", "--memory", "2GiB", "--no-start", "--ssh-key", cliKey)
	r := cmd(t, sock, "export", "web1")
	if r.err != nil || !strings.Contains(r.out, "name: web1") || !strings.Contains(r.out, "cpus: 2") || strings.Contains(r.out, "mac:") {
		t.Fatalf("export: %q, %v", r.out, r.err)
	}
	// Applying what was exported finds nothing to do.
	out := applied(t, sock, "-f", writeManifest(t, r.out))
	if out != "web1: unchanged\n" {
		t.Errorf("apply of the export: %q", out)
	}
	if r := cmd(t, sock, "export", "ghost"); r.err == nil {
		t.Error("exporting a missing instance must fail")
	}
}

func TestApplyPruneDeletesOnlyWhatApplyMadeAndNoManifestMentions(t *testing.T) {
	sock, _ := daemon(t)
	c := client.New(sock)
	ctx := context.Background()
	// An instance made by hand, which no manifest ever mentions.
	if _, err := c.Create(ctx, instance.Spec{Name: "hand1", Image: "debian-13"}); err != nil {
		t.Fatal(err)
	}
	applied(t, sock, "-f", writeManifest(t, webAndDB))
	if got, _ := c.Get(ctx, "web1"); !got.Managed {
		t.Fatal("an instance apply created must be marked managed")
	}
	if got, _ := c.Get(ctx, "hand1"); got.Managed {
		t.Fatal("an instance made by launch must not be")
	}

	onlyWeb := "name: web1\nimage: debian-13\ncpus: 2\nmemory: 2GiB\n"
	// A dry run says what it would do and does it not.
	if out := applied(t, sock, "-f", writeManifest(t, onlyWeb), "--prune", "--dry-run"); out != "web1: unchanged\ndb1: would delete (no longer in the manifests)\n" {
		t.Errorf("dry run:\n%s", out)
	}
	if _, err := c.Get(ctx, "db1"); err != nil {
		t.Fatalf("a dry run deleted db1: %v", err)
	}

	if out := applied(t, sock, "-f", writeManifest(t, onlyWeb), "--prune"); out != "web1: unchanged\ndb1: deleted (no longer in the manifests)\n" {
		t.Errorf("prune:\n%s", out)
	}
	if _, err := c.Get(ctx, "db1"); err == nil {
		t.Error("db1 is still there")
	}
	for _, kept := range []string{"web1", "hand1"} {
		if _, err := c.Get(ctx, kept); err != nil {
			t.Errorf("%s was pruned: %v", kept, err)
		}
	}
}

func TestApplyPruneStopsARunningInstanceFirst(t *testing.T) {
	sock, b := daemon(t)
	applied(t, sock, "-f", writeManifest(t, webAndDB)) // web1 runs
	applied(t, sock, "-f", writeManifest(t, "name: db1\nimage: debian-13\nmemory: 4GiB\nstate: stopped\n"), "--prune")
	stopBeforeDelete := false
	for _, call := range b.CallsSnapshot() {
		if strings.HasPrefix(call, "Stop web1") {
			stopBeforeDelete = true
		}
		if strings.HasPrefix(call, "Delete web1") && !stopBeforeDelete {
			t.Fatal("web1 was deleted while running")
		}
	}
	if !stopBeforeDelete {
		t.Fatalf("web1 was never stopped: %v", b.CallsSnapshot())
	}
}

func TestApplyPruneDoesNothingWhenAnythingFailed(t *testing.T) {
	sock, _ := daemon(t)
	c := client.New(sock)
	applied(t, sock, "-f", writeManifest(t, webAndDB))
	// web1's image cannot change, so this apply fails for web1: db1 must survive although it is not listed.
	r := cmd(t, sock, "apply", "--prune", "-f", writeManifest(t, "name: web1\nimage: debian-12\n"))
	if r.err == nil || !strings.Contains(r.errOut, "not pruning") {
		t.Fatalf("err = %v, stderr %q", r.err, r.errOut)
	}
	if _, err := c.Get(context.Background(), "db1"); err != nil {
		t.Errorf("db1 was pruned after a failure: %v", err)
	}
}

func TestApplyPruneRefusesAnEmptySet(t *testing.T) {
	sock, _ := daemon(t)
	applied(t, sock, "-f", writeManifest(t, webAndDB))
	r := cmd(t, sock, "apply", "--prune", "-f", writeManifest(t, "# nothing here\n"))
	if r.err == nil {
		t.Fatal("pruning against an empty manifest must be refused")
	}
	if got, err := client.New(sock).Get(context.Background(), "web1"); err != nil || got == nil {
		t.Errorf("web1: %v", err)
	}
}
