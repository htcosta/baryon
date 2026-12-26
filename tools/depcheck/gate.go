package main

import (
	"bufio"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// Level of a finding. Only Fail makes the tool exit non-zero.
type Level string

const (
	Pass Level = "pass"
	Warn Level = "warn"
	Fail Level = "FAIL"
)

// Info is everything the gate knows about one module.
type Info struct {
	Path, Version string
	Repo          string // "owner/name" on GitHub; empty when the origin is elsewhere
	Archived      bool
	PushedAt      time.Time
	License       string // SPDX id as reported by GitHub
	Vulns         []string
	Notes         []string // things the report should say about how the facts were got, each a warning
}

// Finding is one problem with a module.
type Finding struct {
	Level Level
	Msg   string
}

// permissive licenses are accepted silently; anything else needs a human look.
var permissive = map[string]bool{
	"MIT": true, "Apache-2.0": true, "BSD-2-Clause": true, "BSD-3-Clause": true,
	"ISC": true, "0BSD": true, "Unlicense": true,
}

// Evaluate applies the dependency policy (docs/requirements.md section 8).
func Evaluate(i Info, now time.Time, maxAge time.Duration) []Finding {
	var out []Finding
	add := func(l Level, format string, a ...any) { out = append(out, Finding{l, fmt.Sprintf(format, a...)}) }

	if len(i.Vulns) > 0 {
		add(Fail, "%s has known vulnerabilities: %s", i.Version, strings.Join(i.Vulns, ", "))
	}
	if i.Repo == "" {
		if strings.HasPrefix(i.Path, "golang.org/x/") {
			// the Go project's own modules: hosted at go.googlesource.com, released with the toolchain's care
			add(Warn, "origin is not on GitHub, health could not be checked")
		} else {
			// A module whose health cannot be looked at is not accepted without somebody having decided so.
			add(Fail, "origin is not on GitHub, so its health cannot be checked: accept it with an exception, or choose another module")
		}
		return out
	}
	for _, n := range i.Notes {
		add(Warn, "%s", n)
	}
	if i.Archived {
		add(Fail, "repository %s is archived", i.Repo)
	}
	if age := now.Sub(i.PushedAt); age > maxAge {
		add(Fail, "no commit for %d days (last push %s, limit %d days)", int(age.Hours()/24), i.PushedAt.Format(time.DateOnly), int(maxAge.Hours()/24))
	}
	switch {
	case permissive[i.License]:
	case i.License == "" || i.License == "NOASSERTION" || i.License == "null":
		add(Warn, "license not recognised by GitHub, review it manually")
	default:
		add(Warn, "license %s is not on the permissive list", i.License)
	}
	return out
}

// maxExceptionTerm is the longest an exception may run from the day it is checked: it is a decision to look at again, not a
// way to stop looking.
const maxExceptionTerm = 180 * 24 * time.Hour

// Exception accepts the findings of one version of one module until it expires. A new version is a new decision.
type Exception struct {
	Module  string
	Version string
	Reason  string
	Expires time.Time
}

// ParseExceptions reads lines of "<module>@<version> | <reason> | <expires YYYY-MM-DD>".
// Blank lines and lines starting with # are ignored; the version and the reason are required.
func ParseExceptions(r io.Reader) ([]Exception, error) {
	var out []Exception
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "|")
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d: want \"<module>@<version> | <reason> | <expires YYYY-MM-DD>\"", n)
		}
		modver, reason, exp := strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), strings.TrimSpace(f[2])
		mod, ver, _ := strings.Cut(modver, "@")
		if mod == "" || ver == "" || reason == "" {
			return nil, fmt.Errorf("line %d: module@version and reason are required (an exception is for one version)", n)
		}
		t, err := time.Parse(time.DateOnly, exp)
		if err != nil {
			return nil, fmt.Errorf("line %d: bad expiry %q: %w", n, exp, err)
		}
		out = append(out, Exception{mod, ver, reason, t})
	}
	return out, sc.Err()
}

// Apply downgrades Fail findings of a module version to Warn while an exception for it is valid. An expired exception is
// reported and does not help, nor does one that runs for longer than maxExceptionTerm from now, nor one for another version.
func Apply(module, version string, fs []Finding, ex []Exception, now time.Time) []Finding {
	for _, e := range ex {
		if e.Module != module {
			continue
		}
		if e.Version != version {
			fs = append(fs, Finding{Warn, fmt.Sprintf("an exception exists for %s %s only (%s): this version needs its own", module, e.Version, e.Reason)})
			continue
		}
		if now.After(e.Expires) {
			return append(fs, Finding{Warn, fmt.Sprintf("exception expired on %s (%s): remove it or renew it", e.Expires.Format(time.DateOnly), e.Reason)})
		}
		if e.Expires.Sub(now) > maxExceptionTerm {
			return append(fs, Finding{Warn, fmt.Sprintf("exception ignored: it ends on %s, more than %d days away (%s): shorten it", e.Expires.Format(time.DateOnly), int(maxExceptionTerm.Hours()/24), e.Reason)})
		}
		out := make([]Finding, 0, len(fs))
		for _, f := range fs {
			if f.Level == Fail {
				f = Finding{Warn, fmt.Sprintf("%s [accepted until %s: %s]", f.Msg, e.Expires.Format(time.DateOnly), e.Reason)}
			}
			out = append(out, f)
		}
		return out
	}
	return fs
}

// githubRepo extracts "owner/name" from a repository URL, or "" if it is not GitHub.
func githubRepo(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Host != "github.com" {
		return ""
	}
	p := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(p) < 2 {
		return ""
	}
	return p[0] + "/" + p[1]
}
