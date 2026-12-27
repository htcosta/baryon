package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/instance"
)

func TestAttachAndEjectISO(t *testing.T) {
	c, b, _, _ := start(t)
	ctx := context.Background()
	c.Create(ctx, instance.Spec{Name: "web1", Image: "debian-13"})
	info, err := c.AttachISO(ctx, "web1", "/isos/tools.iso")
	if err != nil || info.Media != "/isos/tools.iso" {
		t.Fatalf("got %+v, %v", info, err)
	}
	if got, _ := c.Get(ctx, "web1"); got.Media != "/isos/tools.iso" {
		t.Errorf("not kept: %+v", got.Instance)
	}
	info, err = c.EjectISO(ctx, "web1")
	if err != nil || info.Media != "" {
		t.Fatalf("eject: %+v, %v", info, err)
	}
	if calls := b.CallsSnapshot(); calls[len(calls)-2] != "AttachISO web1 /isos/tools.iso" || calls[len(calls)-1] != "EjectISO web1" {
		t.Errorf("calls = %v", calls)
	}
}

func TestISOErrorsAreTypedByStatus(t *testing.T) {
	c, _, _, _ := start(t)
	ctx := context.Background()
	c.Create(ctx, instance.Spec{Name: "web1", Image: "debian-13"})
	c.Create(ctx, instance.Spec{Name: "c1", Kind: instance.KindContainer, Image: "alpine:3"})
	for name, tc := range map[string]struct {
		do   func() error
		want int
		text string
	}{
		"unknown":          {func() error { _, err := c.AttachISO(ctx, "nope", "/x.iso"); return err }, http.StatusNotFound, "nope"},
		"relative path":    {func() error { _, err := c.AttachISO(ctx, "web1", "x.iso"); return err }, http.StatusBadRequest, "absolute"},
		"container":        {func() error { _, err := c.AttachISO(ctx, "c1", "/x.iso"); return err }, http.StatusBadRequest, "no CD-ROM drive"},
		"nothing to eject": {func() error { _, err := c.EjectISO(ctx, "web1"); return err }, http.StatusBadRequest, "no ISO attached"},
	} {
		var e *Error
		if err := tc.do(); !errors.As(err, &e) || e.Status != tc.want || !strings.Contains(e.Message, tc.text) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A body with a field the API does not know is refused, like every other request.
	resp, err := c.http.Do(mustReq(t, http.MethodPut, "http://baryon/v1/instances/web1/iso", `{"path":"/x.iso","force":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: %d", resp.StatusCode)
	}
}

func mustReq(t *testing.T, method, url, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	return req
}
