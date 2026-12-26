package client

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/container"
	"github.com/htcosta/bunk/internal/instance"
)

func runningContainer(t *testing.T, c *Client, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.Create(ctx, instance.Spec{Name: name, Kind: instance.KindContainer, Image: "alpine:3"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, name); err != nil {
		t.Fatal(err)
	}
}

func TestLogsKeepStdoutAndStderrApart(t *testing.T) {
	c, b, _, _ := start(t)
	runningContainer(t, c, "db1")
	var out, errb bytes.Buffer
	if err := c.Logs(context.Background(), "db1", false, 20, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if out.String() != "log line from db1\n" || errb.String() != "error line from db1\n" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "Logs db1 follow=false tail=20" {
		t.Errorf("options were not passed on: %v", calls)
	}
}

func TestFollowedLogsEndWithTheClientsContext(t *testing.T) {
	c, _, _, _ := start(t)
	runningContainer(t, c, "db1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var out bytes.Buffer
	go func() { done <- c.Logs(ctx, "db1", true, -1, &out, nil) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil || !strings.Contains(out.String(), "log line from db1") {
			t.Fatalf("got %v %q", err, out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("following did not end")
	}
}

func TestFollowedLogsEndWhenTheDaemonShutsDown(t *testing.T) {
	c, _, stop, _ := start(t)
	runningContainer(t, c, "db1")
	done := make(chan error, 1)
	go func() { done <- c.Logs(context.Background(), "db1", true, -1, nil, nil) }()
	time.Sleep(300 * time.Millisecond)
	go stop()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("the stream stayed open although the daemon shut down")
	}
}

func TestLogsErrorsAreOrdinaryHTTPErrors(t *testing.T) {
	c, b, _, _ := start(t)
	ctx := context.Background()
	runningContainer(t, c, "db1")
	c.Create(ctx, instance.Spec{Name: "vm1", Image: "debian-13"})
	for name, tc := range map[string]struct {
		inst string
		want int
		text string
	}{"unknown": {"nope", http.StatusNotFound, "nope"}, "a VM": {"vm1", http.StatusBadRequest, "no logs"}} {
		err := c.Logs(ctx, tc.inst, false, -1, nil, nil)
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.want || !strings.Contains(e.Message, tc.text) {
			t.Errorf("%s: %v", name, err)
		}
	}
	b.LogsErr = container.ErrNoEngine
	err := c.Logs(ctx, "db1", false, -1, nil, nil)
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusServiceUnavailable || !strings.Contains(e.Message, "no container engine") {
		t.Errorf("no engine: %v", err)
	}
}

func TestLogsRejectsBadParameters(t *testing.T) {
	c, _, _, _ := start(t)
	runningContainer(t, c, "db1")
	for _, q := range []string{"tail=abc", "tail=-3", "follow=maybe"} {
		resp, err := c.http.Get("http://bunk/v1/instances/db1/logs?" + q)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d", q, resp.StatusCode)
		}
	}
}
