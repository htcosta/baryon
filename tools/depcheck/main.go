// Command depcheck screens every Go module compiled into baryon against the dependency
// policy in docs/requirements.md: not archived, recent activity, permissive license and no
// known vulnerability for the exact version in use. It exits non-zero on any failure.
//
//	go run ./tools/depcheck [-exceptions scripts/depcheck-exceptions.txt] [-max-age 8760h] [./...]
//
// GitHub's answers are cached and the requests spaced out (github.go), so the unauthenticated limit (60 requests an hour per
// address, shared by CI and developers) is rarely reached. Set GITHUB_TOKEN to be sure. When the limit is used up and no
// answer from the last week is kept, a request waits for the reset if that is soon (see maxRateLimitWait) and otherwise fails
// the module with the reset time: an inconclusive check is not a pass.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxRateLimitWait is the longest a rate-limited request will wait for the limit to reset.
const maxRateLimitWait = 25 * time.Minute

// rateLimited reports whether a response is GitHub's "rate limit exceeded" answer, and when the limit resets.
func rateLimited(status int, h http.Header) (reset time.Time, ok bool) {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return time.Time{}, false
	}
	if h.Get("X-RateLimit-Remaining") != "0" {
		return time.Time{}, false // a 403 for another reason
	}
	sec, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// rateLimitWait is how long to wait for a limit that resets at reset: a little past it. It says no
// when that is longer than max.
func rateLimitWait(reset, now time.Time, limit time.Duration) (time.Duration, bool) {
	d := max(reset.Sub(now)+2*time.Second, 2*time.Second)
	return d, d <= limit
}

func main() {
	exFile := flag.String("exceptions", "scripts/depcheck-exceptions.txt", "file with accepted findings (optional)")
	maxAge := flag.Duration("max-age", 365*24*time.Hour, "fail when the last commit is older than this")
	cacheDir := flag.String("cache", defaultCacheDir(), "directory for GitHub's answers, so most runs do not ask again (empty: no cache)")
	spacing := flag.Duration("spacing", requestSpacing, "minimum time between two requests to GitHub (a random quarter more is added)")
	flag.Parse()
	pkgs := flag.Args()
	if len(pkgs) == 0 {
		pkgs = []string{"./..."}
	}
	if err := run(context.Background(), os.Stdout, pkgs, *exFile, *maxAge, &options{cache: newRepoCache(*cacheDir), spacing: *spacing}); err != nil {
		fmt.Fprintln(os.Stderr, "depcheck:", err)
		os.Exit(1)
	}
}

// options are the settings of a run that tests replace.
type options struct {
	cache   *repoCache
	spacing time.Duration
}

// defaultCacheDir is DEPCHECK_CACHE_DIR when set (CI points it at a directory it keeps between jobs), else a folder in
// the user's cache directory.
func defaultCacheDir() string {
	if d := os.Getenv("DEPCHECK_CACHE_DIR"); d != "" {
		return d
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "baryon-depcheck")
	}
	return ""
}

func run(ctx context.Context, out io.Writer, pkgs []string, exFile string, maxAge time.Duration, opt *options) error {
	var ex []Exception
	if f, err := os.Open(exFile); err == nil {
		ex, err = ParseExceptions(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", exFile, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	mods, err := buildModules(ctx, pkgs)
	if err != nil {
		return err
	}
	c := &client{http: &http.Client{Timeout: 30 * time.Second}, token: os.Getenv("GITHUB_TOKEN"), cache: opt.cache, spacing: opt.spacing}
	now := time.Now()

	failed := 0
	for _, m := range mods {
		info, err := c.fetch(ctx, m)
		var fs []Finding
		if err != nil {
			fs = []Finding{{Fail, "could not check: " + err.Error()}}
		} else {
			fs = Apply(m.Path, m.Version, Evaluate(info, now, maxAge), ex, now)
		}
		status := Pass
		for _, f := range fs {
			if f.Level == Fail {
				status = Fail
			} else if f.Level == Warn && status == Pass {
				status = Warn
			}
		}
		if status == Fail {
			failed++
		}
		fmt.Fprintf(out, "%-5s %s %s", status, m.Path, m.Version)
		if err == nil && info.Repo != "" {
			fmt.Fprintf(out, "  (%s, pushed %s, %s)", info.Repo, info.PushedAt.Format(time.DateOnly), cmp.Or(info.License, "no license"))
		}
		fmt.Fprintln(out)
		for _, f := range fs {
			fmt.Fprintf(out, "        %s: %s\n", f.Level, f.Msg)
		}
	}
	fmt.Fprintf(out, "\n%d modules checked, %d failed\n", len(mods), failed)
	if failed > 0 {
		return fmt.Errorf("%d modules failed the dependency policy", failed)
	}
	return nil
}

type module struct{ Path, Version string }

// buildModules lists the third-party modules that are actually compiled in, not everything in go.mod.
func buildModules(ctx context.Context, pkgs []string) ([]module, error) {
	args := append([]string{"list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}"}, pkgs...)
	cmd := exec.CommandContext(ctx, "go", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	seen := map[module]bool{}
	var mods []module
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		if m := (module{f[0], f[1]}); !seen[m] {
			seen[m] = true
			mods = append(mods, m)
		}
	}
	slices.SortFunc(mods, func(a, b module) int { return cmp.Compare(a.Path, b.Path) })
	return mods, nil
}

type client struct {
	http  *http.Client
	token string

	// the GitHub side (github.go); the zero values mean the real API, no cache, no spacing and the real clock
	api     string
	cache   *repoCache
	spacing time.Duration
	last    time.Time
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

func (c *client) getJSON(ctx context.Context, method, url string, body io.Reader, hdr map[string]string, into any) error {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, url, body)
		if err != nil {
			return err
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusOK {
			defer resp.Body.Close()
			return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(into)
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		resp.Body.Close()
		if reset, limited := rateLimited(resp.StatusCode, resp.Header); limited {
			wait, ok := rateLimitWait(reset, time.Now(), maxRateLimitWait)
			if !ok || body != nil || attempt > 0 { // too far away, or a request that cannot be sent again
				return fmt.Errorf("%s %s: the GitHub API rate limit is used up (it resets at %s): set GITHUB_TOKEN or run again later",
					method, url, reset.Format(time.TimeOnly))
			}
			fmt.Fprintf(os.Stderr, "depcheck: GitHub API rate limit used up, waiting %s for it to reset (set GITHUB_TOKEN to avoid this)\n", wait.Round(time.Second))
			select {
			case <-time.After(wait):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return fmt.Errorf("%s %s: %s %s", method, url, resp.Status, strings.TrimSpace(string(msg)))
	}
}

func (c *client) fetch(ctx context.Context, m module) (Info, error) {
	info := Info{Path: m.Path, Version: m.Version}

	// The module proxy records where a version was built from.
	var meta struct{ Origin struct{ URL string } }
	if err := c.getJSON(ctx, "GET", "https://proxy.golang.org/"+escapePath(m.Path)+"/@v/"+m.Version+".info", nil, nil, &meta); err != nil {
		return info, err
	}
	info.Repo = githubRepo(meta.Origin.URL)

	var osv struct{ Vulns []struct{ ID string } }
	q, _ := json.Marshal(map[string]any{"version": m.Version, "package": map[string]string{"name": m.Path, "ecosystem": "Go"}})
	if err := c.getJSON(ctx, "POST", "https://api.osv.dev/v1/query", bytes.NewReader(q), nil, &osv); err != nil {
		return info, err
	}
	for _, v := range osv.Vulns {
		info.Vulns = append(info.Vulns, v.ID)
	}

	if info.Repo == "" {
		return info, nil
	}
	facts, notes, err := c.githubFacts(ctx, info.Repo)
	if err != nil {
		return info, err
	}
	info.Archived, info.PushedAt, info.License, info.Notes = facts.Archived, facts.PushedAt, facts.License, notes
	return info, nil
}

// escapePath applies the module proxy's case encoding: upper-case letters become "!" + lower-case.
func escapePath(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}
