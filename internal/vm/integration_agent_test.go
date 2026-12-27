//go:build integration

package vm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

// TestRealAgentInstall boots a real Debian guest with agent: true and checks that cloud-init
// installs the agent from the seed and that systemd runs it. It needs BARYON_AGENT_BIN, a linux/amd64
// baryon binary (CGO_ENABLED=0 go build ./cmd/bn), as well as the environment of TestRealCloudInit.
//
// The vsock device itself is left out (this needs vhost_vsock on the host, which many boxes
// lack), so this proves the guest side only: the seed, the install script, the service and the
// agent starting. It does not prove a connection from the host.
func TestRealAgentInstall(t *testing.T) {
	m, storage := realManager(t)
	golden(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"))
	bin := needEnv(t, "BARYON_AGENT_BIN")
	m.cfg.AgentBinary = func() (string, error) { return bin, nil }
	m.testNoVsock = true
	ctx := context.Background()

	if _, err := m.Create(ctx, instance.Spec{
		Name: "ag1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked, Agent: true,
		CPUs: 4, Memory: 1 * instance.GiB, Kernel: needEnv(t, "BARYON_KERNEL"), Initrd: needEnv(t, "BARYON_INITRD"),
		Cmdline: "console=ttyS0 root=/dev/vda1 rootwait ro",
		// The user's own user-data must keep working next to the agent install: its runcmd runs after
		// the vendor scripts and reports what they did.
		CloudInit: &instance.CloudInit{
			UserData: "#cloud-config\nruncmd:\n  - [ sh, -c, \"sleep 5; echo BARYONAGENT active=$(systemctl is-active baryon-agent) ver=$(/usr/local/bin/bn version) listening=$(journalctl -u baryon-agent --no-pager -o cat | grep -c 'listening for the host') AGENTEND > /dev/console\" ]\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "ag1"); err != nil {
		t.Fatal(err)
	}
	out := consoleUntil(t, m, "ag1", "AGENTEND", 14*time.Minute) // the marker is the last word, so the line is complete
	line := out[strings.Index(out, "BARYONAGENT active="):]
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	t.Log(line)
	if !strings.Contains(line, "active=active") || !strings.Contains(line, "listening=1") {
		t.Errorf("the agent is not running in the guest: %q", line)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal(err)
	}
	m.Stop(ctx, "ag1", false)
}
