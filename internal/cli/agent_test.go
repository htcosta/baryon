package cli

import (
	"bytes"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/agent"
)

func TestAgentCommandServesAndStopsWithItsContext(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	old := agentListen
	agentListen = func() (net.Listener, error) { return l, nil }
	defer func() { agentListen = old }()

	var stderr bytes.Buffer
	root := NewRoot(Options{Stdout: &bytes.Buffer{}, Stderr: &stderr})
	root.SetArgs([]string{"agent"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	// Allow rejects anything that is not the host, which a unix peer never is: the agent drops it.
	var c net.Conn
	for i := 0; i < 100; i++ {
		if c, err = net.Dial("unix", sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	fc := agent.NewStreamConn(c)
	f, _ := agent.NewFrame(agent.TypeRequest, agent.Request{Version: agent.Version, Argv: []string{"true"}})
	fc.WriteFrame(f)
	if _, err := fc.ReadFrame(); err == nil {
		t.Fatal("the agent answered a peer that is not the host")
	}
	fc.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("agent returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not stop")
	}
	if !strings.Contains(stderr.String(), "listening for the host") {
		t.Fatalf("stderr: %q", stderr.String())
	}
}

func TestAgentCommandExplainsMissingVsock(t *testing.T) {
	old := agentListen
	agentListen = func() (net.Listener, error) { return nil, errors.New("operation not supported") }
	defer func() { agentListen = old }()
	root := NewRoot(Options{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	root.SetArgs([]string{"agent"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "vsock") || !strings.Contains(err.Error(), "operation not supported") {
		t.Fatalf("got %v", err)
	}
}
