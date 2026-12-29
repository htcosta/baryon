package main

// What GitHub says about a repository (archived, last push, licence), asked for politely. The answer changes slowly and
// GitHub allows an anonymous caller only 60 requests an hour per address, which every CI job, pull request run and
// developer on the same network shares. So:
//
//   - an answer is kept on disk, and one younger than cacheFresh is used without asking again;
//   - an older one is asked about with If-None-Match, and a "304 not modified" does not count against the limit;
//   - requests are spaced out (requestSpacing, plus up to a quarter more at random) so a run never fires them all at once;
//   - when the limit is used up anyway, an answer from the last cacheStale is used with a warning instead of failing the
//     run, and with no such answer the check fails as before (an inconclusive check is not a pass).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	githubAPI      = "https://api.github.com"
	cacheFresh     = 12 * time.Hour
	cacheStale     = 7 * 24 * time.Hour
	requestSpacing = 2 * time.Second
)

// ghFacts is what the policy needs from GitHub.
type ghFacts struct {
	Archived bool      `json:"archived"`
	PushedAt time.Time `json:"pushed_at"`
	License  string    `json:"license"` // SPDX id; empty when GitHub has none
}

type cacheEntry struct {
	ETag      string    `json:"etag"`
	FetchedAt time.Time `json:"fetched_at"`
	Facts     ghFacts   `json:"facts"`
}

// repoCache keeps one small JSON file per repository. A nil cache, or a directory that cannot be used, just means that
// every answer is asked for.
type repoCache struct{ dir string }

func newRepoCache(dir string) *repoCache {
	if dir == "" {
		return nil
	}
	return &repoCache{dir: dir}
}

func (c *repoCache) file(repo string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, strings.ReplaceAll(repo, "/", "__"))
	return filepath.Join(c.dir, safe+".json")
}

func (c *repoCache) load(repo string) (cacheEntry, bool) {
	if c == nil {
		return cacheEntry{}, false
	}
	b, err := os.ReadFile(c.file(repo))
	if err != nil {
		return cacheEntry{}, false
	}
	var e cacheEntry
	if json.Unmarshal(b, &e) != nil || e.FetchedAt.IsZero() {
		return cacheEntry{}, false
	}
	return e, true
}

// store writes the entry; a failure is not one for the check.
func (c *repoCache) store(repo string, e cacheEntry) {
	if c == nil {
		return
	}
	b, err := json.Marshal(e)
	if err != nil || os.MkdirAll(c.dir, 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(c.dir, ".entry-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), c.file(repo)) != nil {
		os.Remove(tmp.Name())
	}
}

// rateLimitError is GitHub's "used up", with the time the limit resets.
type rateLimitError struct {
	url   string
	reset time.Time
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("GET %s: the GitHub API rate limit is used up (it resets at %s): set GITHUB_TOKEN or run again later",
		e.url, e.reset.Format(time.TimeOnly))
}

// space waits until requestSpacing has passed since the previous request to GitHub, plus a random quarter of it. The first
// request goes at once.
func (c *client) space(ctx context.Context) error {
	if c.spacing > 0 && !c.last.IsZero() {
		wait := c.spacing + rand.N(c.spacing/4+1) - c.clock().Sub(c.last) //nolint:gosec // jitter between requests, not a secret
		if wait > 0 {
			if err := c.pause(ctx, wait); err != nil {
				return err
			}
		}
	}
	c.last = c.clock()
	return nil
}

func (c *client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *client) pause(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// githubFacts returns the facts about repo and notes that belong in the report (an answer that is not fresh).
func (c *client) githubFacts(ctx context.Context, repo string) (ghFacts, []string, error) {
	now := c.clock()
	prev, have := c.cache.load(repo)
	if have && now.Sub(prev.FetchedAt) < cacheFresh {
		return prev.Facts, nil, nil
	}
	usable := have && now.Sub(prev.FetchedAt) < cacheStale
	facts, etag, notModified, err := c.requestRepo(ctx, repo, prev, have, usable)
	var rl *rateLimitError
	switch {
	case err == nil && notModified:
		prev.FetchedAt = now
		c.cache.store(repo, prev)
		return prev.Facts, nil, nil
	case err == nil:
		c.cache.store(repo, cacheEntry{ETag: etag, FetchedAt: now, Facts: facts})
		return facts, nil, nil
	case errors.As(err, &rl) && usable:
		note := fmt.Sprintf("the GitHub rate limit is used up (it resets at %s): using the answer of %s",
			rl.reset.Format(time.TimeOnly), prev.FetchedAt.Format(time.DateOnly))
		return prev.Facts, []string{note}, nil
	}
	return ghFacts{}, nil, err
}

// requestRepo asks GitHub, conditionally when it has an earlier answer. When the limit is used up it waits for a reset that
// is near, unless an earlier answer can stand in (usable), in which case it gives up at once.
func (c *client) requestRepo(ctx context.Context, repo string, prev cacheEntry, have, usable bool) (facts ghFacts, etag string, notModified bool, err error) {
	api := c.api
	if api == "" {
		api = githubAPI
	}
	url := api + "/repos/" + repo
	for attempt := 0; ; attempt++ {
		if err := c.space(ctx); err != nil {
			return ghFacts{}, "", false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return ghFacts{}, "", false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		if have && prev.ETag != "" {
			req.Header.Set("If-None-Match", prev.ETag)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return ghFacts{}, "", false, err
		}
		switch {
		case resp.StatusCode == http.StatusNotModified:
			resp.Body.Close()
			return ghFacts{}, "", true, nil
		case resp.StatusCode == http.StatusOK:
			defer resp.Body.Close()
			var gh struct {
				ghFacts
				License *struct {
					SPDX string `json:"spdx_id"`
				} `json:"license"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&gh); err != nil {
				return ghFacts{}, "", false, fmt.Errorf("GET %s: %w", url, err)
			}
			f := gh.ghFacts
			f.License = ""
			if gh.License != nil {
				f.License = gh.License.SPDX
			}
			return f, resp.Header.Get("ETag"), false, nil
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		resp.Body.Close()
		reset, limited := rateLimited(resp.StatusCode, resp.Header)
		if !limited {
			return ghFacts{}, "", false, fmt.Errorf("GET %s: %s %s", url, resp.Status, strings.TrimSpace(string(msg)))
		}
		wait, near := rateLimitWait(reset, c.clock(), maxRateLimitWait)
		if usable || !near || attempt > 0 {
			return ghFacts{}, "", false, &rateLimitError{url: url, reset: reset}
		}
		fmt.Fprintf(os.Stderr, "depcheck: GitHub API rate limit used up, waiting %s for it to reset (set GITHUB_TOKEN to avoid this)\n", wait.Round(time.Second))
		if err := c.pause(ctx, wait); err != nil {
			return ghFacts{}, "", false, err
		}
	}
}
