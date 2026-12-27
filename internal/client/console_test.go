package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

func running(t *testing.T, c *Client, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.Create(ctx, instance.Spec{Name: name, Image: "debian-13"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, name); err != nil {
		t.Fatal(err)
	}
}

func readUntil(t *testing.T, con *Console, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		b, err := con.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v (got %q, want %q)", err, got.String(), want)
		}
		got.Write(b)
	}
	return got.String()
}

func TestConsoleStreamsBothWays(t *testing.T) {
	c, _, _, _ := start(t)
	running(t, c, "web1")
	con, err := c.Console(context.Background(), "web1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer con.Close()
	readUntil(t, con, "fake console history")
	if err := con.Write(context.Background(), []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, con, "echo: ls")
}

func TestConsoleHistoryIsOptional(t *testing.T) {
	c, b, _, _ := start(t)
	running(t, c, "web1")
	con, err := c.Console(context.Background(), "web1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer con.Close()
	con.Write(context.Background(), []byte("x"))
	if got := readUntil(t, con, "echo: x"); strings.Contains(got, "history") {
		t.Errorf("history was sent: %q", got)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "Console web1 history=false" {
		t.Errorf("calls = %v", calls)
	}
}

func TestConsoleEndsWithAReasonWhenTheInstanceStops(t *testing.T) {
	c, _, _, _ := start(t)
	running(t, c, "web1")
	con, _ := c.Console(context.Background(), "web1", false)
	defer con.Close()
	if _, err := c.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ended *ConsoleEnded
	for {
		if _, err := con.Read(ctx); err != nil {
			if !errors.As(err, &ended) {
				t.Fatalf("err = %v", err)
			}
			break
		}
	}
	if !strings.Contains(ended.Reason, "stopped") {
		t.Errorf("reason = %q", ended.Reason)
	}
}

func TestConsoleErrorsBeforeTheUpgradeAreOrdinaryErrors(t *testing.T) {
	c, _, _, _ := start(t)
	c.Create(context.Background(), instance.Spec{Name: "web1", Image: "debian-13"})
	for name, tc := range map[string]struct {
		inst string
		want int
	}{"stopped": {"web1", http.StatusConflict}, "unknown": {"nope", http.StatusNotFound}} {
		_, err := c.Console(context.Background(), tc.inst, true)
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.want || !strings.Contains(e.Message, tc.inst) {
			t.Errorf("%s: err = %v (%T), want status %d", name, err, err, tc.want)
		}
	}
}

func TestConsoleEndsWhenTheDaemonShutsDown(t *testing.T) {
	c, _, stop, _ := start(t)
	running(t, c, "web1")
	con, _ := c.Console(context.Background(), "web1", false)
	defer con.Close()
	go stop()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for {
		if _, err := con.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the console stayed open although the daemon shut down")
			}
			return
		}
	}
}
