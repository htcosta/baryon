package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/api/apitest"
	"github.com/htcosta/bunk/internal/instance"
)

func runningWithVNC(t *testing.T, c *Client, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.Create(ctx, instance.Spec{Name: name, Image: "debian-13", VNC: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(ctx, name); err != nil {
		t.Fatal(err)
	}
}

func TestVNCCarriesBytesBothWays(t *testing.T) {
	c, _, _, _ := start(t)
	runningWithVNC(t, c, "web1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := c.VNC(ctx, "web1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	banner := make([]byte, len(apitest.FakeRFB))
	if _, err := io.ReadFull(conn, banner); err != nil || string(banner) != apitest.FakeRFB {
		t.Fatalf("banner %q, %v", banner, err)
	}
	// Binary data, including bytes that are not valid text, comes back unchanged.
	payload := []byte{0, 1, 2, 0xff, 0xfe, 'R', 'F', 'B', 0x80}
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != string(payload) {
		t.Fatalf("echo %v, %v", got, err)
	}
}

func TestVNCCarriesALargeFramebufferUpdate(t *testing.T) {
	c, _, _, _ := start(t)
	runningWithVNC(t, c, "web1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := c.VNC(ctx, "web1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.ReadFull(conn, make([]byte, len(apitest.FakeRFB)))
	const n = 3 << 20
	go conn.Write([]byte(strings.Repeat("p", n)))
	got, err := io.ReadFull(conn, make([]byte, n))
	if err != nil || got != n {
		t.Fatalf("got %d of %d bytes, %v", got, n, err)
	}
}

func TestVNCErrorsBeforeTheUpgradeAreOrdinaryErrors(t *testing.T) {
	c, _, _, _ := start(t)
	ctx := context.Background()
	c.Create(ctx, instance.Spec{Name: "stopped1", Image: "debian-13", VNC: true})
	c.Create(ctx, instance.Spec{Name: "plain1", Image: "debian-13"})
	c.Start(ctx, "plain1")
	for name, tc := range map[string]struct {
		inst string
		want int
		text string
	}{
		"unknown":    {"nope", http.StatusNotFound, "nope"},
		"stopped":    {"stopped1", http.StatusConflict, "stopped1"},
		"no display": {"plain1", http.StatusConflict, "vnc: true"},
	} {
		_, err := c.VNC(ctx, tc.inst)
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.want || !strings.Contains(e.Message, tc.text) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVNCEndsWhenTheClientClosesOrTheDaemonStops(t *testing.T) {
	c, _, stop, _ := start(t)
	runningWithVNC(t, c, "web1")
	conn, err := c.VNC(context.Background(), "web1")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close() // the viewer goes away: the daemon must not keep the console connection

	conn2, err := c.VNC(context.Background(), "web1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	go func() { time.Sleep(200 * time.Millisecond); stop() }()
	conn2.SetReadDeadline(time.Now().Add(8 * time.Second))
	_, err = io.Copy(io.Discard, conn2)
	if err != nil && strings.Contains(err.Error(), "deadline") {
		t.Fatal("the stream stayed open although the daemon shut down")
	}
}

func TestOpenVNCWeb(t *testing.T) {
	c, b, _, _ := start(t)
	runningWithVNC(t, c, "web1")
	ctx := context.Background()
	s, err := c.OpenVNCWeb(ctx, "web1", 30*time.Minute)
	if err != nil || s.URL != apitest.FakeWebURL || s.Expires.IsZero() {
		t.Fatalf("got %+v, %v", s, err)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-1] != "OpenVNCWeb web1 ttl=30m0s" {
		t.Errorf("the ttl was not passed on: %v", calls)
	}
	if _, err := c.OpenVNCWeb(ctx, "web1", 0); err != nil {
		t.Errorf("default ttl: %v", err)
	}
	resp, err := c.http.Post("http://bunk/v1/instances/web1/vnc/web?ttl=soon", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a bad ttl: %d", resp.StatusCode)
	}
}

func TestOpenVNCWebErrors(t *testing.T) {
	c, _, _, _ := start(t)
	ctx := context.Background()
	c.Create(ctx, instance.Spec{Name: "stopped1", Image: "debian-13", VNC: true})
	c.Create(ctx, instance.Spec{Name: "plain1", Image: "debian-13"})
	c.Start(ctx, "plain1")
	for name, tc := range map[string]struct {
		inst string
		want int
	}{"unknown": {"nope", http.StatusNotFound}, "stopped": {"stopped1", http.StatusConflict}, "no display": {"plain1", http.StatusConflict}} {
		_, err := c.OpenVNCWeb(ctx, tc.inst, 0)
		var e *Error
		if !errors.As(err, &e) || e.Status != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}
