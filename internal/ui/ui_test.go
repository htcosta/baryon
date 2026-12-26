package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func env(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

func TestColourFollowsTheModeAndTheEnvironment(t *testing.T) {
	var buf bytes.Buffer // not a terminal
	for _, tc := range []struct {
		name string
		mode string
		env  func(string) string
		want bool
	}{
		{"auto on a pipe", "auto", env(), false},
		{"always", "always", env(), true},
		{"always beats NO_COLOR: it was asked for", "always", env("NO_COLOR", "1"), true},
		{"never", "never", env("CLICOLOR_FORCE", "1"), false},
		{"CLICOLOR_FORCE colours a pipe", "auto", env("CLICOLOR_FORCE", "1"), true},
		{"NO_COLOR beats CLICOLOR_FORCE", "auto", env("CLICOLOR_FORCE", "1", "NO_COLOR", "1"), false},
		{"CLICOLOR_FORCE=0 is off", "auto", env("CLICOLOR_FORCE", "0"), false},
		{"an unknown mode is auto", "rainbow", env(), false},
	} {
		if got := New(&buf, tc.mode, tc.env).Color; got != tc.want {
			t.Errorf("%s: colour = %v, want %v", tc.name, got, tc.want)
		}
	}
	if New(&buf, "always", env()).Rich {
		t.Error("a pipe is not rich, whatever the colour")
	}
}

func TestUnicodeNeedsAUTF8LocaleAndASmartTerminal(t *testing.T) {
	var buf bytes.Buffer
	for _, tc := range []struct {
		env  func(string) string
		want bool
	}{
		{env("LANG", "en_US.UTF-8"), true},
		{env("LC_ALL", "C.utf8"), true},
		{env("LC_ALL", "C", "LANG", "en_US.UTF-8"), false}, // LC_ALL wins
		{env(), false},
		{env("LANG", "en_US.UTF-8", "TERM", "dumb"), false},
	} {
		if got := New(&buf, "auto", tc.env).Unicode; got != tc.want {
			t.Errorf("unicode = %v, want %v", got, tc.want)
		}
	}
}

func TestNothingIsColouredWhenColourIsOff(t *testing.T) {
	u := UI{}
	for _, s := range []string{u.Green("a"), u.Yellow("a"), u.Red("a"), u.Cyan("a"), u.Dim("a"), u.Bold("a"), u.State("running"), u.OK(), u.Fail()} {
		if strings.Contains(s, "\x1b") {
			t.Errorf("escape code in %q", s)
		}
	}
	if got := (UI{Color: true}).Green("a"); got != "\x1b[32ma\x1b[0m" {
		t.Errorf("green = %q", got)
	}
	if (UI{Color: true}).Green("") != "" {
		t.Error("an empty string must stay empty")
	}
}

func TestAResultIsAPlainLineOffTheTerminalAndAGlyphLineOnIt(t *testing.T) {
	if got := (UI{}).Result(Good, "web1", "started"); got != "web1: started" {
		t.Errorf("plain = %q", got)
	}
	rich := UI{Rich: true, Unicode: true}
	if got := rich.Result(Good, "web1", "started"); got != "✔ web1 started" {
		t.Errorf("rich = %q", got)
	}
	if got := rich.Result(Bad, "web1", "failed"); got != "✘ web1 failed" {
		t.Errorf("bad = %q", got)
	}
	if got := (UI{Rich: true}).Result(Warning, "web1", "slow"); got != "! web1 slow" {
		t.Errorf("ascii warning = %q", got)
	}
	if got := (UI{Rich: true}).Result(Good, "web1", "up"); got != "ok web1 up" {
		t.Errorf("ascii good = %q", got)
	}
}

func TestStateColoursByMeaningAndOnlyDrawsADotOnATerminal(t *testing.T) {
	c := UI{Color: true}
	if got := c.State("running"); got != "\x1b[32mrunning\x1b[0m" {
		t.Errorf("running = %q", got)
	}
	if !strings.HasPrefix(c.State("stopped"), "\x1b[33m") || !strings.HasPrefix(c.State("crashed"), "\x1b[31m") {
		t.Error("stopped should be yellow and anything else red")
	}
	r := UI{Rich: true, Unicode: true}
	if r.State("running") != "● running" || r.State("stopped") != "○ stopped" {
		t.Errorf("dots: %q %q", r.State("running"), r.State("stopped"))
	}
}

func TestAnErrorHasAMessageHintsAndTheCauseDimmed(t *testing.T) {
	u := UI{}
	got := u.Error("web1 did not start", "bunk set web1 --memory 1GiB\nor free memory", "qemu: cannot allocate")
	want := "bunk: web1 did not start\n  -> bunk set web1 --memory 1GiB\n  -> or free memory\n  qemu: cannot allocate\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := u.Error("same", "", "same"); got != "bunk: same\n" {
		t.Errorf("a cause equal to the message is not repeated: %q", got)
	}
}

func TestAnErrorOnATerminalLeadsWithAGlyph(t *testing.T) {
	if got := (UI{Rich: true, Unicode: true}).Error("boom", "", ""); got != "✘ boom\n" {
		t.Errorf("got %q", got)
	}
	if got := (UI{Rich: true}).Error("boom", "", ""); got != "fail boom\n" {
		t.Errorf("ascii: %q", got)
	}
}

func TestTableAlignsByWhatIsVisible(t *testing.T) {
	var plain, coloured bytes.Buffer
	rows := func(u UI) [][]string {
		return [][]string{{"web1", u.Green("running"), "1"}, {"database", u.Yellow("stopped"), "16"}}
	}
	hdr := []string{"NAME", "STATE", "CPU"}
	(UI{}).Table(&plain, hdr, rows(UI{}))
	cu := UI{Color: true}
	cu.Table(&coloured, hdr, rows(cu))
	want := "NAME      STATE    CPU\nweb1      running  1\ndatabase  stopped  16\n"
	if plain.String() != want {
		t.Errorf("plain:\n%q\nwant\n%q", plain.String(), want)
	}
	if got := StripANSI(coloured.String()); got != want {
		t.Errorf("coloured, stripped:\n%q\nwant\n%q", got, want)
	}
	if !strings.Contains(coloured.String(), "\x1b[2mNAME") {
		t.Error("the header should be dim")
	}
}

func TestBytesAndAge(t *testing.T) {
	for n, want := range map[int64]string{500: "500B", 1 << 10: "1Ki", 768 << 20: "768Mi", 10 << 30: "10Gi", 3 << 29: "1.5Gi"} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %s, want %s", n, got, want)
		}
	}
	for s, want := range map[int64]string{-1: "0s", 5: "5s", 90: "1m", 7200: "2h", 3 * 86400: "3d"} {
		if got := Age(s); got != want {
			t.Errorf("Age(%d) = %s, want %s", s, got, want)
		}
	}
}

func TestATaskPrintsOnlyItsResultOffTheTerminal(t *testing.T) {
	var buf bytes.Buffer
	task := (UI{}).Start(&buf, "waiting")
	task.Update("still waiting")
	task.Finish("web1: up")
	task.Finish("again: ignored")
	if buf.String() != "web1: up\n" {
		t.Errorf("output = %q", buf.String())
	}
}

func TestATaskOnATerminalSpinsThenIsReplacedByItsResult(t *testing.T) {
	var buf bytes.Buffer
	u := UI{Rich: true, Unicode: true}
	task := u.start(&buf, "waiting", time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	task.Finish("✔ web1 up")
	out := buf.String()
	if !strings.Contains(out, "waiting") || !strings.HasSuffix(out, "\r\x1b[2K✔ web1 up\n") {
		t.Errorf("output = %q", out)
	}
}
