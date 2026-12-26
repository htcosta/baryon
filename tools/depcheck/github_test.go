package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ghServer answers /repos/x/y like GitHub: 200 with an ETag, 304 for a matching If-None-Match, or "rate limit" when told.
type ghServer struct {
	*httptest.Server
	mu           sync.Mutex
	requests     int
	etags        []string // the If-None-Match values received
	limited      bool
	limitedFirst int // answer "rate limit" to this many requests, then normally
	resetAt      time.Time
	archived     bool
	lastTimes    []time.Time
}

func newGHServer(t *testing.T) *ghServer {
	t.Helper()
	g := &ghServer{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.requests++
		g.lastTimes = append(g.lastTimes, time.Now())
		g.etags = append(g.etags, r.Header.Get("If-None-Match"))
		if g.limited || g.requests <= g.limitedFirst {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(g.resetAt.Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != "/repos/x/y" && r.URL.Path != "/repos/x/z" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		fmt.Fprintf(w, `{"archived":%t,"pushed_at":"2026-12-01T00:00:00Z","license":{"spdx_id":"MIT"}}`, g.archived)
	}))
	t.Cleanup(g.Close)
	return g
}

// fakeClock is a clock that only moves when the test says or a sleep happens.
type fakeClock struct {
	t      time.Time
	sleeps []time.Duration
}

func (f *fakeClock) now() time.Time { return f.t }
func (f *fakeClock) sleep(_ context.Context, d time.Duration) error {
	f.sleeps = append(f.sleeps, d)
	f.t = f.t.Add(d)
	return nil
}

func testClient(t *testing.T, g *ghServer, clk *fakeClock) *client {
	t.Helper()
	return &client{http: g.Client(), api: g.URL, cache: newRepoCache(t.TempDir()), now: clk.now, sleep: clk.sleep}
}

func TestAnAnswerIsKeptAndUsedWithoutAskingAgainWhileFresh(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	c := testClient(t, g, clk)
	f, notes, err := c.githubFacts(context.Background(), "x/y")
	if err != nil || notes != nil || f.License != "MIT" || f.Archived || f.PushedAt.IsZero() {
		t.Fatalf("first: %+v %v %v", f, notes, err)
	}
	clk.t = clk.t.Add(cacheFresh - time.Minute)
	if f2, _, err := c.githubFacts(context.Background(), "x/y"); err != nil || f2 != f {
		t.Fatalf("second: %+v %v", f2, err)
	}
	if g.requests != 1 {
		t.Errorf("%d requests: a fresh answer must be used without asking", g.requests)
	}
}

func TestAnOldAnswerIsAskedAboutConditionallyAndANotModifiedRenewsIt(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	c := testClient(t, g, clk)
	c.githubFacts(context.Background(), "x/y")
	clk.t = clk.t.Add(cacheFresh + time.Minute)
	f, notes, err := c.githubFacts(context.Background(), "x/y")
	if err != nil || notes != nil || f.License != "MIT" {
		t.Fatalf("%+v %v %v", f, notes, err)
	}
	if g.requests != 2 || g.etags[1] != `"v1"` {
		t.Fatalf("requests %d, If-None-Match %q: the second request must be conditional", g.requests, g.etags)
	}
	// the 304 renewed the entry, so a little later nothing is asked
	clk.t = clk.t.Add(time.Hour)
	c.githubFacts(context.Background(), "x/y")
	if g.requests != 2 {
		t.Errorf("%d requests: after a 304 the answer is fresh again", g.requests)
	}
}

func TestAChangedRepositoryIsSeenAfterTheAnswerGrowsOld(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	c := testClient(t, g, clk)
	c.githubFacts(context.Background(), "x/y")
	g.archived = true
	// the server's ETag stays "v1" and it would answer 304: drop the entry's etag so the change is sent in full
	e, _ := c.cache.load("x/y")
	e.ETag = ""
	e.FetchedAt = clk.t.Add(-cacheFresh - time.Hour)
	c.cache.store("x/y", e)
	f, _, err := c.githubFacts(context.Background(), "x/y")
	if err != nil || !f.Archived {
		t.Errorf("an archived repository must be seen once the answer is old: %+v %v", f, err)
	}
}

func TestWhenTheLimitIsUsedUpARecentAnswerStandsInWithAWarning(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	c := testClient(t, g, clk)
	c.githubFacts(context.Background(), "x/y")
	g.limited, g.resetAt = true, now.Add(40*time.Minute)
	clk.t = clk.t.Add(3 * 24 * time.Hour)
	f, notes, err := c.githubFacts(context.Background(), "x/y")
	if err != nil || f.License != "MIT" {
		t.Fatalf("%+v %v", f, err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "rate limit") || !strings.Contains(notes[0], "2026-12-09") {
		t.Errorf("notes = %q: the warning must say the limit is used up and which day the answer is from", notes)
	}
	if len(clk.sleeps) != 0 {
		t.Errorf("slept %v: with an answer to fall back on there is nothing to wait for", clk.sleeps)
	}
	// and the finding is a warning in the report, not a pass
	fs := Evaluate(Info{Repo: "x/y", PushedAt: f.PushedAt, License: f.License, Notes: notes}, clk.t, maxAge)
	if levels(fs) != "warn" {
		t.Errorf("findings %s, want one warning", levels(fs))
	}
}

func TestWithoutAnAnswerToFallBackOnTheLimitFailsTheCheck(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	g.limited, g.resetAt = true, now.Add(2*time.Hour) // far away: no waiting
	c := testClient(t, g, clk)
	if _, _, err := c.githubFacts(context.Background(), "x/y"); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("want the rate limit error, got %v", err)
	}
	// an answer older than a week no longer stands in
	g.limited = false
	c.githubFacts(context.Background(), "x/y")
	g.limited, clk.t = true, clk.t.Add(cacheStale+time.Hour)
	if _, notes, err := c.githubFacts(context.Background(), "x/y"); err == nil || notes != nil {
		t.Errorf("a week-old answer must not stand in, got %v %v", notes, err)
	}
}

func TestANearResetIsWaitedOutOnceWhenThereIsNothingToFallBackOn(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	g.limitedFirst, g.resetAt = 1, now.Add(time.Minute)
	c := testClient(t, g, clk)
	f, _, err := c.githubFacts(context.Background(), "x/y")
	if err != nil || f.License != "MIT" {
		t.Fatalf("%+v %v: after waiting for the reset the second request must succeed", f, err)
	}
	if g.requests != 2 || len(clk.sleeps) != 1 || clk.sleeps[0] < time.Minute || clk.sleeps[0] > 2*time.Minute {
		t.Errorf("%d requests and sleeps %v: one wait of a little over a minute, then one more request", g.requests, clk.sleeps)
	}
}

func TestRequestsToGitHubAreSpacedOut(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	c := testClient(t, g, clk)
	c.spacing = 2 * time.Second
	for _, repo := range []string{"x/y", "x/z", "x/y2"} {
		c.githubFacts(context.Background(), repo) // the last is a 404: it still counts as a request
	}
	if g.requests != 3 {
		t.Fatalf("%d requests", g.requests)
	}
	if len(clk.sleeps) != 2 {
		t.Fatalf("sleeps %v: the first request goes at once and each later one waits", clk.sleeps)
	}
	for _, d := range clk.sleeps {
		if d < 2*time.Second || d > 2*time.Second+500*time.Millisecond+time.Millisecond {
			t.Errorf("a wait of %s is outside the spacing of 2s plus up to a quarter", d)
		}
	}
}

func TestAnErrorIsNotCachedAndNoCacheMeansEveryAnswerIsAsked(t *testing.T) {
	g, clk := newGHServer(t), &fakeClock{t: now}
	c := testClient(t, g, clk)
	if _, _, err := c.githubFacts(context.Background(), "x/missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("want a 404 error, got %v", err)
	}
	if _, ok := c.cache.load("x/missing"); ok {
		t.Error("an error was cached")
	}
	c.cache = nil
	c.githubFacts(context.Background(), "x/y")
	c.githubFacts(context.Background(), "x/y")
	if g.requests != 3 {
		t.Errorf("%d requests, want 3 (1 failed + 2 uncached)", g.requests)
	}
}

func TestTheCacheFileNameIsSafe(t *testing.T) {
	c := newRepoCache("/c")
	for repo, want := range map[string]string{"owner/name": "/c/owner__name.json", "../../etc/x": "/c/..__..__etc__x.json", "a b/c;d": "/c/a_b__c_d.json"} {
		if got := c.file(repo); got != want || strings.Contains(strings.TrimPrefix(got, "/c/"), "/") {
			t.Errorf("file(%q) = %q, want %q", repo, got, want)
		}
	}
}
