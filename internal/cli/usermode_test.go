package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/doctor"
	"github.com/htcosta/baryon/internal/netd"
	"github.com/htcosta/baryon/internal/podman/podmantest"
)

// userDirs are the directories of a user for a test, short enough for a unix socket in the runtime one.
func userDirs(t *testing.T) config.UserDirs {
	t.Helper()
	rt := filepath.Dir(shortSock(t))
	return config.UserDirs{Config: t.TempDir(), Data: t.TempDir(), Runtime: rt}
}

func TestAUsersBaryonReadsOnlyTheUsersOwnFile(t *testing.T) {
	d := userDirs(t)
	r := run(t, Options{UserDirs: &d}, "config", "show")
	if r.err != nil || !strings.Contains(r.out, d.Socket()) || !strings.Contains(r.out, d.Storage()) || strings.Contains(r.out, "/var/lib/baryon") {
		t.Fatalf("defaults of a user: %v\n%s", r.err, r.out)
	}
	if !strings.Contains(r.out, "group: \"\"") || strings.Contains(r.out, "baryon0") {
		t.Errorf("a user's defaults have no group and no networks yet:\n%s", r.out)
	}

	os.MkdirAll(filepath.Dir(d.ConfigFile()), 0o755)
	os.WriteFile(d.ConfigFile(), []byte("qemu:\n  accel: tcg\n"), 0o600)
	r = run(t, Options{UserDirs: &d}, "config", "show")
	if r.err != nil || !strings.Contains(r.out, "accel: tcg") || !strings.Contains(r.out, d.Socket()) {
		t.Errorf("the user's file goes on top of the user's defaults: %v\n%s", r.err, r.out)
	}

	// root's baryon (no UserDirs) is what it was
	r = run(t, Options{}, "--config", writeConfig(t, ""), "config", "show")
	if r.err != nil || !strings.Contains(r.out, "/var/lib/baryon") || !strings.Contains(r.out, "group: baryon") {
		t.Errorf("the system defaults changed: %v\n%s", r.err, r.out)
	}
}

// A daemon run by a user: its socket, its directory and its storage are the user's own, nobody else's, and the client finds it
// without being told where it is.
func TestADaemonRunByAUserIsPrivateAndFoundWithoutFlags(t *testing.T) {
	e := podmantest.Start(t)
	d := userDirs(t)
	os.MkdirAll(filepath.Dir(d.ConfigFile()), 0o755)
	os.WriteFile(d.ConfigFile(), []byte("podman:\n  socket: unix://"+e.Socket+"\n"), 0o600)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var errOut bytes.Buffer
	go func() {
		root := NewRoot(Options{Version: "test", Stdout: &bytes.Buffer{}, Stderr: &errOut, UserDirs: &d})
		root.SetArgs([]string{"daemon"})
		root.ExecuteContext(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	if err := client.New(d.Socket()).WaitReady(context.Background(), 10*time.Second); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}

	for path, want := range map[string]os.FileMode{d.Socket(): 0o600, filepath.Dir(d.Socket()): 0o700, d.Storage(): 0o700} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v (%v)", path, fi.Mode(), want, err)
		}
	}

	o := Options{UserDirs: &d}
	if r := run(t, o, "launch", "c1", "--container", "--image", "alpine:3", "--", "sleep", "60"); r.err != nil {
		t.Fatalf("launch with no flags: %v %s", r.err, r.errOut)
	}
	if r := run(t, o, "list"); r.err != nil || !strings.Contains(r.out, "c1") {
		t.Errorf("list with no flags: %v\n%s", r.err, r.out)
	}
	status := run(t, o, "status")
	if status.err != nil || !strings.Contains(status.out, d.Socket()) {
		t.Errorf("status: %v\n%s", status.err, status.out)
	}
	// status sums up what doctor finds for the same daemon: the checks of a user are not those of the system daemon
	var checks []doctor.Result
	if err := json.Unmarshal([]byte(run(t, o, "doctor", "--json").out), &checks); err != nil {
		t.Fatal(err)
	}
	var bad []string
	for _, c := range checks {
		if c.Level == doctor.Fail || c.Level == doctor.Warn {
			bad = append(bad, c.Name)
		}
	}
	want := strings.Join(bad, ", ")
	if want == "" {
		want = "all checks pass"
	}
	if !strings.Contains(status.out, want) {
		t.Errorf("status does not sum up doctor (%q):\n%s", want, status.out)
	}
}

func TestAUsersClientFallsBackToTheSystemDaemonAndNamesItsOwnSocketOtherwise(t *testing.T) {
	d := userDirs(t)
	o := Options{UserDirs: &d}

	// nothing running: the message names the user's socket, where a daemon is to be started
	r := run(t, o, "status")
	if r.err == nil || !strings.Contains(r.out, d.Socket()) {
		t.Fatalf("no daemon: %v\n%s", r.err, r.out)
	}

	// a system daemon, in the group of the user: the client uses it when the user has none of their own
	sysSock, _ := daemon(t)
	sysCfg := writeConfig(t, "daemon:\n  socket: "+sysSock+"\n")
	old := systemConfigPath
	systemConfigPath = sysCfg
	t.Cleanup(func() { systemConfigPath = old })
	r = run(t, o, "status")
	if r.err != nil || !strings.Contains(r.out, sysSock) {
		t.Errorf("fallback to the system daemon: %v\n%s", r.err, r.out)
	}

	// an explicit socket is never second-guessed
	r = run(t, o, "--socket", filepath.Join(filepath.Dir(d.Socket()), "none.sock"), "status")
	if r.err == nil || strings.Contains(r.out, sysSock) {
		t.Errorf("--socket must be taken as given: %v\n%s", r.err, r.out)
	}
}

// A user's networks are the helper's, with the domain and resolvers the user chose: their own configuration cannot change what a network is.
func TestUserNetworksAreTheHelpersWithTheUsersDomain(t *testing.T) {
	infos := []netd.NetworkInfo{
		{Name: "default", Mode: "nat", Bridge: "baryon0", Subnet: "10.10.0.0/24", Isolated: true, Up: true},
		{Name: "lan", Mode: "bridged", Bridge: "br0", Up: true},
	}
	own := map[string]config.Network{
		"default": {Domain: "lab.test", DNS: []string{"9.9.9.9"}},
		"lan":     {Domain: "ignored.test"}, // a bridged network has no DNS of ours
		"gone":    {Domain: "x.test"},
	}
	var said []string
	got := userNetworks(infos, own, func(f string, a ...any) { said = append(said, fmt.Sprintf(f, a...)) })
	d := got["default"]
	if d.Mode != "nat" || d.Bridge != "baryon0" || d.Subnet != "10.10.0.0/24" || !d.Isolated || d.Domain != "lab.test" || d.DNS[0] != "9.9.9.9" {
		t.Errorf("default: %+v", d)
	}
	if l := got["lan"]; l.Domain != "" || l.Mode != "bridged" {
		t.Errorf("lan: %+v", l)
	}
	if _, ok := got["gone"]; ok || len(said) != 1 || !strings.Contains(said[0], "gone") {
		t.Errorf("a network the helper does not offer: %v, said %v", got, said)
	}
}
