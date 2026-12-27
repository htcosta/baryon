// Package ui is how the baryon CLI looks: colours, glyphs, tables, progress. Every command prints through it so the
// output is consistent, and so it can be plain when nobody is watching a terminal: a pipe, a file, a CI log and a
// test all get text without escape codes, and colour never carries a meaning that the words do not.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// UI says how output to one writer is dressed.
type UI struct {
	Color   bool // ANSI colours and weights
	Unicode bool // glyphs such as ✔ and ●, rather than ASCII
	Rich    bool // the writer is a terminal: lines are redrawn for progress, results carry a glyph
}

// IsTerminal reports whether w is a terminal.
func IsTerminal(w any) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// New decides how to dress output to w. mode is "auto" (colour on a terminal, unless NO_COLOR is set or TERM is
// dumb), "always" or "never"; getenv is os.Getenv outside tests. An unknown mode is "auto".
func New(w io.Writer, mode string, getenv func(string) string) UI {
	if getenv == nil {
		getenv = os.Getenv
	}
	term := IsTerminal(w)
	dumb := getenv("TERM") == "dumb"
	u := UI{Rich: term && !dumb}
	switch mode {
	case "always":
		u.Color = true
	case "never":
	default:
		force := getenv("CLICOLOR_FORCE")
		u.Color = (term && !dumb && getenv("NO_COLOR") == "") || (force != "" && force != "0" && getenv("NO_COLOR") == "")
	}
	u.Unicode = !dumb && isUTF8(getenv)
	return u
}

func isUTF8(getenv func(string) string) bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := getenv(k); v != "" {
			v = strings.ToLower(v)
			return strings.Contains(v, "utf-8") || strings.Contains(v, "utf8")
		}
	}
	return false
}

func (u UI) sgr(code, s string) string {
	if !u.Color || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// The palette. Green is healthy, yellow needs attention or is not running, red is wrong, cyan is a thing to copy
// (a name, an address), dim is secondary.
func (u UI) Green(s string) string  { return u.sgr("32", s) }
func (u UI) Yellow(s string) string { return u.sgr("33", s) }
func (u UI) Red(s string) string    { return u.sgr("31", s) }
func (u UI) Cyan(s string) string   { return u.sgr("36", s) }
func (u UI) Dim(s string) string    { return u.sgr("2", s) }
func (u UI) Bold(s string) string   { return u.sgr("1", s) }

func (u UI) glyph(unicode, ascii string) string {
	if u.Unicode {
		return unicode
	}
	return ascii
}

// Glyphs for results.
func (u UI) OK() string    { return u.Green(u.glyph("✔", "ok")) }
func (u UI) Fail() string  { return u.Red(u.glyph("✘", "fail")) }
func (u UI) Warn() string  { return u.Yellow("!") }
func (u UI) Arrow() string { return u.glyph("→", "->") }

// Level of a result line.
type Level int

const (
	Good Level = iota
	Warning
	Bad
)

// Result is one line saying what happened to subject. On a terminal it is "✔ web1 started"; anywhere else it is
// "web1: started", which is what scripts have always seen.
func (u UI) Result(l Level, subject, what string) string {
	if !u.Rich {
		return subject + ": " + what
	}
	g := u.OK()
	switch l {
	case Warning:
		g = u.Warn()
	case Bad:
		g = u.Fail()
	}
	return g + " " + u.Cyan(subject) + " " + what
}

// State colours an instance state: running is green, stopped yellow, anything else red. On a terminal it leads with
// a dot, filled for running; elsewhere it is the bare word.
func (u UI) State(state string) string {
	switch state {
	case "running":
		return u.Green(u.dot("●", "*") + state)
	case "stopped":
		return u.Yellow(u.dot("○", "-") + state)
	}
	return u.Red(u.dot("●", "!") + state)
}

func (u UI) dot(unicode, ascii string) string {
	if !u.Rich {
		return ""
	}
	return u.glyph(unicode, ascii) + " "
}

// Error is how a failure is shown: the message, what to do about it, and the underlying cause dimmed. On a terminal
// it leads with ✘; anywhere else with "baryon:", as it always has, so logs and scripts see no glyph.
func (u UI) Error(msg, hint, cause string) string {
	var b strings.Builder
	lead := "baryon:"
	if u.Rich {
		lead = u.Fail()
	}
	fmt.Fprintf(&b, "%s %s\n", lead, u.Bold(msg))
	if hint != "" {
		for _, line := range strings.Split(hint, "\n") {
			fmt.Fprintf(&b, "  %s %s\n", u.Cyan(u.Arrow()), line)
		}
	}
	if cause != "" && cause != msg {
		fmt.Fprintf(&b, "  %s\n", u.Dim(cause))
	}
	return b.String()
}
