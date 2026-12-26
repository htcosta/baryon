package ui

import "io"

// What a guest prints is text from somebody who is not trusted. A terminal does more than show it: an escape sequence can set the
// window title, write to the clipboard (OSC 52), ask the terminal to answer (which types the answer into the shell), move the
// cursor over what is already on screen or reset it. SafeTerminal passes the text, the line breaks and the colours (SGR) through
// and drops the rest. It is for output that is shown to a person (bunk logs on a terminal); an interactive console is the
// guest's own terminal session and is not filtered.

// maxStringSeq bounds what is swallowed after an unterminated string sequence (OSC, DCS, ...), so that one stray sequence cannot
// hide everything printed after it.
const maxStringSeq = 4096

const (
	stNormal = iota
	stEsc
	stCSI
	stString // OSC, DCS, SOS, PM or APC, up to BEL or ESC \
	stStringEsc
)

type safeTerminal struct {
	w     io.Writer
	state int
	csi   []byte // an SGR sequence being read, from the parameters on
	skip  int    // bytes dropped in the string sequence so far
}

// SafeTerminal returns a writer that passes text and colours to w and drops every other control sequence and control
// character. It keeps its state between writes, so a sequence split across two of them is still dropped.
func SafeTerminal(w io.Writer) io.Writer { return &safeTerminal{w: w} }

func (s *safeTerminal) Write(p []byte) (int, error) {
	out := make([]byte, 0, len(p))
	for _, b := range p {
		switch s.state {
		case stNormal:
			switch {
			case b == 0x1b:
				s.state = stEsc
			case b == '\n' || b == '\r' || b == '\t' || (b >= 0x20 && b != 0x7f):
				out = append(out, b)
			}
		case stEsc:
			switch b {
			case '[':
				s.state, s.csi = stCSI, s.csi[:0]
			case ']', 'P', 'X', '^', '_':
				s.state, s.skip = stString, 0
			default: // ESC c (reset), ESC = and the rest: dropped with the byte after it
				s.state = stNormal
			}
		case stCSI:
			switch {
			case b >= 0x20 && b <= 0x3f && len(s.csi) < 64: // parameters and intermediates
				s.csi = append(s.csi, b)
			case b >= 0x40 && b <= 0x7e:
				if b == 'm' && onlySGRParams(s.csi) {
					out = append(out, 0x1b, '[')
					out = append(out, s.csi...)
					out = append(out, 'm')
				}
				s.state = stNormal
			default: // a control byte or too long: the sequence is abandoned
				s.state = stNormal
			}
		case stString:
			s.skip++
			switch {
			case b == 0x07:
				s.state = stNormal
			case b == 0x1b:
				s.state = stStringEsc
			case s.skip > maxStringSeq:
				s.state = stNormal
			}
		case stStringEsc:
			if b == '\\' {
				s.state = stNormal
			} else {
				s.state = stString
				s.skip++
			}
		}
	}
	if len(out) > 0 {
		if _, err := s.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// onlySGRParams reports whether the parameters are digits, ';' and ':' only: a colour or an attribute and nothing a terminal
// would take for another command (a private marker such as '?' or '>' makes it one).
func onlySGRParams(p []byte) bool {
	for _, b := range p {
		if !(b >= '0' && b <= '9') && b != ';' && b != ':' {
			return false
		}
	}
	return true
}
