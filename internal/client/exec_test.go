package client

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/agent"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/vm"
)

func runningWithAgent(t *testing.T, c *Client, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.Create(ctx, instance.Spec{Name: name, Image: "debian-13", Agent: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, name); err != nil {
		t.Fatal(err)
	}
}

func TestExecRunsACommandThroughTheDaemon(t *testing.T) {
	c, b, _, _ := start(t)
	runningWithAgent(t, c, "web1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := c.Exec(ctx, "web1", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb strings.Builder
	exit, err := agent.Run(ctx, conn, agent.Request{Argv: []string{"sh", "-c", "cat; echo oops >&2; exit 4"}},
		agent.IO{Stdin: strings.NewReader("hello through the daemon\n"), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "hello through the daemon\n" || errb.String() != "oops\n" || exit.Code != 4 {
		t.Fatalf("got %q %q %+v", out.String(), errb.String(), exit)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "DialAgent web1 wait=2m0s" {
		t.Errorf("the wait was not passed on: %v", calls)
	}
}

func TestExecOnATerminal(t *testing.T) {
	c, _, _, _ := start(t)
	runningWithAgent(t, c, "web1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := c.Exec(ctx, "web1", 0)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	exit, err := agent.Run(ctx, conn, agent.Request{Argv: []string{"sh", "-c", "tty; stty size"}, TTY: true, Rows: 40, Cols: 120}, agent.IO{Stdout: &out})
	if err != nil || exit.Code != 0 || !strings.Contains(out.String(), "/dev/pts/") || !strings.Contains(out.String(), "40 120") {
		t.Fatalf("got %q %+v %v", out.String(), exit, err)
	}
}

func TestExecErrorsBeforeTheUpgradeAreOrdinaryErrors(t *testing.T) {
	c, b, _, _ := start(t)
	ctx := context.Background()
	c.Create(ctx, instance.Spec{Name: "stopped1", Image: "debian-13", Agent: true})
	c.Create(ctx, instance.Spec{Name: "plain1", Image: "debian-13"})
	c.Start(ctx, "plain1")
	runningWithAgent(t, c, "silent1")
	b.AgentErr = errors.New("connection reset by peer")
	// The backend's own error text, as the real manager wraps it.
	b.AgentErr = errors.Join(vm.ErrAgentUnreachable, b.AgentErr)

	for name, tc := range map[string]struct {
		inst string
		want int
		text string
	}{
		"stopped":     {"stopped1", http.StatusConflict, "stopped1"},
		"unknown":     {"nope", http.StatusNotFound, "nope"},
		"no agent":    {"plain1", http.StatusConflict, "agent: true"},
		"unreachable": {"silent1", http.StatusServiceUnavailable, "unreachable"},
	} {
		_, err := c.Exec(ctx, tc.inst, 0)
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.want || !strings.Contains(e.Message, tc.text) {
			t.Errorf("%s: err = %v (%T), want status %d containing %q", name, err, err, tc.want, tc.text)
		}
	}
}

func TestExecEndsWhenTheDaemonShutsDown(t *testing.T) {
	c, _, stop, _ := start(t)
	runningWithAgent(t, c, "web1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := c.Exec(ctx, "web1", 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(500 * time.Millisecond); stop() }()
	_, err = agent.Run(ctx, conn, agent.Request{Argv: []string{"sleep", "60"}}, agent.IO{})
	if !errors.Is(err, agent.ErrConnectionLost) || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("got %v", err)
	}
}

func TestExecKillsTheCommandWhenTheClientLeaves(t *testing.T) {
	c, _, _, _ := start(t)
	runningWithAgent(t, c, "web1")
	pidfile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := c.Exec(ctx, "web1", 0)
	if err != nil {
		t.Fatal(err)
	}
	go agent.Run(ctx, conn, agent.Request{Argv: []string{"sh", "-c", "echo $$ > " + pidfile + "; exec sleep 60"}}, agent.IO{})
	var pid int
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(pidfile); strings.HasSuffix(string(b), "\n") {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("the command did not start")
	}
	cancel() // the client goes away
	for time.Now().Before(deadline.Add(10 * time.Second)) {
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); err != nil {
			return
		}
		if b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); strings.Contains(string(b), ") Z") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the command kept running after the client left")
}

func TestExecRefusesFramesOnlyAnAgentMaySend(t *testing.T) {
	c, _, _, _ := start(t)
	runningWithAgent(t, c, "web1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := c.Exec(ctx, "web1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	f, _ := agent.NewFrame(agent.TypeRequest, agent.Request{Version: agent.Version, Argv: []string{"sleep", "60"}})
	conn.WriteFrame(f)
	conn.WriteFrame(agent.Frame{Type: agent.TypeExit, Data: []byte(`{"code":0}`)})
	for {
		if _, err := conn.ReadFrame(); err != nil {
			if reason, ok := agent.CloseReason(err); !ok || !strings.Contains(reason, "not one a client may send") {
				t.Fatalf("err = %v, reason %q", err, reason)
			}
			return
		}
	}
}
