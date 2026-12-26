package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	now    = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	maxAge = 365 * 24 * time.Hour
)

func healthy() Info {
	return Info{Path: "x/y", Version: "v1.0.0", Repo: "x/y", PushedAt: now.AddDate(0, -1, 0), License: "MIT"}
}

func levels(fs []Finding) string {
	var s []string
	for _, f := range fs {
		s = append(s, string(f.Level))
	}
	return strings.Join(s, ",")
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Info)
		want   string
	}{
		{"healthy", func(*Info) {}, ""},
		{"archived", func(i *Info) { i.Archived = true }, "FAIL"},
		{"stale", func(i *Info) { i.PushedAt = now.AddDate(-2, 0, 0) }, "FAIL"},
		{"exactly at the limit passes", func(i *Info) { i.PushedAt = now.Add(-maxAge) }, ""},
		{"vulnerable", func(i *Info) { i.Vulns = []string{"GO-2026-1"} }, "FAIL"},
		{"license unknown", func(i *Info) { i.License = "NOASSERTION" }, "warn"},
		{"license empty", func(i *Info) { i.License = "" }, "warn"},
		{"license copyleft", func(i *Info) { i.License = "GPL-3.0" }, "warn"},
		{"not on github is not accepted by itself", func(i *Info) { i.Repo = ""; i.PushedAt = time.Time{} }, "FAIL"},
		{"the go project's modules are not on github", func(i *Info) { i.Path = "golang.org/x/sys"; i.Repo = ""; i.PushedAt = time.Time{} }, "warn"},
		{"not on github but vulnerable", func(i *Info) { i.Repo = ""; i.Vulns = []string{"X"} }, "FAIL,FAIL"},
		{"several problems", func(i *Info) { i.Archived = true; i.License = "GPL-3.0"; i.Vulns = []string{"X"} }, "FAIL,FAIL,warn"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			i := healthy()
			tc.mutate(&i)
			if got := levels(Evaluate(i, now, maxAge)); got != tc.want {
				t.Errorf("levels = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseExceptions(t *testing.T) {
	ex, err := ParseExceptions(strings.NewReader("# comment\n\nx/y@v1.2.3 | upstream is stable | 2027-03-01\n"))
	if err != nil || len(ex) != 1 || ex[0].Module != "x/y" || ex[0].Version != "v1.2.3" || ex[0].Reason != "upstream is stable" || ex[0].Expires.Year() != 2027 {
		t.Fatalf("ex=%+v err=%v", ex, err)
	}
	for _, bad := range []string{"x/y@v1 | no expiry", "x/y@v1 |  | 2027-01-01", " | r | 2027-01-01", "x/y@v1 | r | tomorrow", "a | b | c | d", "x/y | r | 2027-01-01", "x/y@ | r | 2027-01-01", "@v1 | r | 2027-01-01"} {
		if _, err := ParseExceptions(strings.NewReader(bad)); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

func TestApply(t *testing.T) {
	fs := []Finding{{Fail, "archived"}, {Warn, "license"}}
	valid := []Exception{{"x/y", "v1.0.0", "frozen but fine", now.AddDate(0, 5, 0)}}
	got := Apply("x/y", "v1.0.0", fs, valid, now)
	if levels(got) != "warn,warn" || !strings.Contains(got[0].Msg, "frozen but fine") {
		t.Errorf("valid exception: %v", got)
	}
	if got := Apply("other", "v1.0.0", fs, valid, now); levels(got) != "FAIL,warn" {
		t.Errorf("exception for another module applied: %v", got)
	}
	// a new version is a new decision
	if got := Apply("x/y", "v1.1.0", fs, valid, now); levels(got) != "FAIL,warn,warn" || !strings.Contains(got[2].Msg, "this version needs its own") {
		t.Errorf("an exception for v1.0.0 applied to v1.1.0, or went unmentioned: %v", got)
	}
	// and an exception is not a way to stop looking
	forever := []Exception{{"x/y", "v1.0.0", "never mind", now.AddDate(10, 0, 0)}}
	if got := Apply("x/y", "v1.0.0", fs, forever, now); levels(got) != "FAIL,warn,warn" || !strings.Contains(got[2].Msg, "shorten it") {
		t.Errorf("an exception that runs for ten years must be ignored: %v", got)
	}
	atCap := []Exception{{"x/y", "v1.0.0", "at the cap", now.Add(maxExceptionTerm)}}
	if got := Apply("x/y", "v1.0.0", fs, atCap, now); levels(got) != "warn,warn" {
		t.Errorf("an exception of exactly the longest term is allowed: %v", got)
	}
	expired := []Exception{{"x/y", "v1.0.0", "old", now.AddDate(0, -1, 0)}}
	got = Apply("x/y", "v1.0.0", fs, expired, now)
	if levels(got) != "FAIL,warn,warn" || !strings.Contains(got[2].Msg, "expired") {
		t.Errorf("expired exception must not help and must be reported: %v", got)
	}
	// The input slice must not be modified.
	if fs[0].Level != Fail {
		t.Error("Apply modified its input")
	}
}

func TestGithubRepo(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/spf13/cobra":      "spf13/cobra",
		"https://github.com/yaml/go-yaml.git": "yaml/go-yaml",
		"https://github.com/moby/moby/":       "moby/moby",
		"https://gitlab.com/x/y":              "",
		"https://github.com/onlyowner":        "",
		"":                                    "",
		"https://go.googlesource.com/sys":     "",
	} {
		if got := githubRepo(in); got != want {
			t.Errorf("githubRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEscapePath(t *testing.T) {
	if got := escapePath("github.com/BurntSushi/toml"); got != "github.com/!burnt!sushi/toml" {
		t.Errorf("got %q", got)
	}
}

func TestRateLimited(t *testing.T) {
	hdr := func(remaining, reset string) http.Header {
		h := http.Header{}
		h.Set("X-RateLimit-Remaining", remaining)
		h.Set("X-RateLimit-Reset", reset)
		return h
	}
	at, ok := rateLimited(403, hdr("0", "1800000000"))
	if !ok || !at.Equal(time.Unix(1_800_000_000, 0)) {
		t.Errorf("a 403 with no requests left: %v %v", at, ok)
	}
	if _, ok := rateLimited(429, hdr("0", "1800000000")); !ok {
		t.Error("429 is a rate limit answer too")
	}
	for name, tc := range map[string]struct {
		status int
		h      http.Header
	}{
		"requests left":   {403, hdr("7", "1800000000")}, // a 403 for another reason: private, blocked
		"not a limit":     {404, hdr("0", "1800000000")},
		"fine":            {200, hdr("0", "1800000000")},
		"no reset header": {403, http.Header{"X-Ratelimit-Remaining": {"0"}}},
		"garbage reset":   {403, hdr("0", "soon")},
	} {
		if _, ok := rateLimited(tc.status, tc.h); ok {
			t.Errorf("%s was taken for a rate limit", name)
		}
	}
}

func TestRateLimitWait(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	if d, ok := rateLimitWait(now.Add(5*time.Minute), now, 25*time.Minute); !ok || d != 5*time.Minute+2*time.Second {
		t.Errorf("soon: %v %v", d, ok)
	}
	if d, ok := rateLimitWait(now.Add(-time.Minute), now, 25*time.Minute); !ok || d != 2*time.Second {
		t.Errorf("a reset already past: %v %v", d, ok)
	}
	if d, ok := rateLimitWait(now.Add(time.Hour), now, 25*time.Minute); ok {
		t.Errorf("an hour is too long to wait: %v", d)
	}
}

func limitedServer(t *testing.T, reset time.Time, thenOK bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 || !thenOK {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"API rate limit exceeded"}`)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestGetJSONWaitsOutANearRateLimitAndRetriesOnce(t *testing.T) {
	srv, hits := limitedServer(t, time.Now(), true) // resets now: a wait of a few seconds at most
	c := &client{http: srv.Client()}
	var out struct{ OK bool }
	start := time.Now()
	if err := c.getJSON(context.Background(), "GET", srv.URL, nil, nil, &out); err != nil || !out.OK {
		t.Fatalf("got %+v, %v", out, err)
	}
	if hits.Load() != 2 || time.Since(start) < time.Second {
		t.Errorf("%d requests after %s: it should have waited for the reset and asked again", hits.Load(), time.Since(start))
	}
}

func TestGetJSONFailsAtOnceWhenTheResetIsFarAway(t *testing.T) {
	srv, hits := limitedServer(t, time.Now().Add(2*time.Hour), true)
	c := &client{http: srv.Client()}
	start := time.Now()
	err := c.getJSON(context.Background(), "GET", srv.URL, nil, nil, &struct{}{})
	if err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") || !strings.Contains(err.Error(), "resets at") {
		t.Fatalf("got %v", err)
	}
	if hits.Load() != 1 || time.Since(start) > 2*time.Second {
		t.Errorf("%d requests, %s: it must not wait two hours", hits.Load(), time.Since(start))
	}
}

func TestGetJSONDoesNotReplayARequestWithABody(t *testing.T) {
	srv, hits := limitedServer(t, time.Now(), true)
	c := &client{http: srv.Client()}
	err := c.getJSON(context.Background(), "POST", srv.URL, strings.NewReader("{}"), nil, &struct{}{})
	if err == nil || hits.Load() != 1 {
		t.Errorf("%d requests, err %v: a body that was sent cannot be sent again", hits.Load(), err)
	}
}

func TestGetJSONStopsWaitingWhenTheContextEnds(t *testing.T) {
	srv, _ := limitedServer(t, time.Now().Add(10*time.Minute), true)
	c := &client{http: srv.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.getJSON(ctx, "GET", srv.URL, nil, nil, &struct{}{}); err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("err %v after %s", err, time.Since(start))
	}
}

func TestOtherErrorsAreNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := &client{http: srv.Client()}
	if err := c.getJSON(context.Background(), "GET", srv.URL, nil, nil, &struct{}{}); err == nil || hits.Load() != 1 {
		t.Errorf("%d requests, %v", hits.Load(), err)
	}
}
