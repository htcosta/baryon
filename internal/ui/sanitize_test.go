package ui

import (
	"bytes"
	"strings"
	"testing"
)

func sanitize(chunks ...string) string {
	var b bytes.Buffer
	w := SafeTerminal(&b)
	for _, c := range chunks {
		w.Write([]byte(c))
	}
	return b.String()
}

func TestTextLineBreaksAndColoursPassThrough(t *testing.T) {
	in := "login: \x1b[1;31mroot\x1b[0m\r\n\tcafé ✔ \x1b[38;5;208mx\x1b[m\n"
	if got := sanitize(in); got != in {
		t.Errorf("got %q, want %q", got, in)
	}
}

func TestSequencesThatDoMoreThanColourAreDropped(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"set the window title":      {"a\x1b]0;owned\x07b", "ab"},
		"set the title, ST ended":   {"a\x1b]2;owned\x1b\\b", "ab"},
		"write the clipboard":       {"a\x1b]52;c;SGVsbG8=\x07b", "ab"},
		"device status query":       {"a\x1b[6nb", "ab"},
		"device attributes":         {"a\x1b[cb\x1b[>cb", "abb"},
		"cursor movement and clear": {"a\x1b[2J\x1b[H\x1b[10Ab", "ab"},
		"reset the terminal":        {"a\x1bcb", "ab"},
		"report window size":        {"a\x1b[18tb", "ab"},
		"DCS string":                {"a\x1bP1$r\x1b\\b", "ab"},
		"APC string":                {"a\x1b_secret\x1b\\b", "ab"},
		"private SGR-looking":       {"a\x1b[?25mb", "ab"},
		"bell and backspace":        {"a\x07\x08b\x7f", "ab"},
		"a lone escape at the end":  {"ab\x1b", "ab"},
	} {
		if got := sanitize(tc.in); got != tc.want {
			t.Errorf("%s: %q gave %q, want %q", name, tc.in, got, tc.want)
		}
	}
}

func TestASequenceSplitAcrossWritesIsStillDropped(t *testing.T) {
	if got := sanitize("a\x1b]0;ow", "ned\x07", "b\x1b[", "6n", "c"); got != "abc" {
		t.Errorf("got %q", got)
	}
	if got := sanitize("\x1b[3", "1;1", "mred\x1b", "[0m"); got != "\x1b[31;1mred\x1b[0m" {
		t.Errorf("a colour split across writes: %q", got)
	}
}

func TestAnUnterminatedStringDoesNotHideEverythingAfterIt(t *testing.T) {
	got := sanitize("a\x1b]0;" + strings.Repeat("x", maxStringSeq*2) + "after")
	if !strings.HasSuffix(got, "after") || !strings.HasPrefix(got, "a") {
		t.Errorf("the text after a runaway string sequence was swallowed: %q", got[:min(len(got), 40)])
	}
}

func TestWriteReportsTheBytesItWasGiven(t *testing.T) {
	var b bytes.Buffer
	n, err := SafeTerminal(&b).Write([]byte("a\x1b]0;x\x07b"))
	if err != nil || n != 8 || b.String() != "ab" {
		t.Errorf("n=%d err=%v out=%q", n, err, b.String())
	}
}
