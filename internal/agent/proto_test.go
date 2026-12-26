package agent

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := []Frame{{TypeStdin, []byte("hello")}, {TypeStdinEOF, nil}, {TypeStdout, bytes.Repeat([]byte{0}, MaxFrame)}}
	for _, f := range in {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range in {
		got, err := ReadFrame(&buf)
		if err != nil || got.Type != want.Type || !bytes.Equal(got.Data, want.Data) {
			t.Fatalf("frame %d: got %v %v", i, got.Type, err)
		}
	}
	if _, err := ReadFrame(&buf); err != io.EOF {
		t.Fatalf("want a clean EOF at the end, got %v", err)
	}
}

func TestFrameSizeLimit(t *testing.T) {
	if err := WriteFrame(io.Discard, Frame{Type: TypeStdin, Data: make([]byte, MaxFrame+1)}); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("write: %v", err)
	}
	// A header announcing more than the limit is refused before anything is allocated.
	hdr := []byte{TypeStdin, 0xff, 0xff, 0xff, 0xff}
	if _, err := ReadFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("read: %v", err)
	}
}

func TestTruncatedFrame(t *testing.T) {
	var buf bytes.Buffer
	WriteFrame(&buf, Frame{Type: TypeStdin, Data: []byte("hello")})
	b := buf.Bytes()
	for _, n := range []int{2, 5, 8} {
		if _, err := ReadFrame(bytes.NewReader(b[:n])); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("cut at %d: got %v", n, err)
		}
	}
}

func TestMessageForm(t *testing.T) {
	f := Frame{Type: TypeStdout, Data: []byte("x")}
	got, err := Unmarshal(f.Marshal())
	if err != nil || got.Type != f.Type || string(got.Data) != "x" {
		t.Fatalf("got %+v %v", got, err)
	}
	if _, err := Unmarshal(nil); err == nil {
		t.Fatal("an empty message is not a frame")
	}
	if _, err := Unmarshal(make([]byte, MaxFrame+2)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestRequestValidation(t *testing.T) {
	ok := Request{Version: Version, Argv: []string{"ls", "-l"}, Env: []string{"A=b"}, Cwd: "/tmp"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]Request{
		"version":    {Version: 2},
		"empty cmd":  {Version: Version, Argv: []string{""}},
		"nul":        {Version: Version, Argv: []string{"a\x00"}},
		"env":        {Version: Version, Env: []string{"=x"}},
		"cwd":        {Version: Version, Cwd: "relative"},
		"term":       {Version: Version, Term: "a\nb"},
		"huge arg":   {Version: Version, Argv: []string{"x", strings.Repeat("a", maxArgBytes+1)}},
		"many args":  {Version: Version, Argv: make([]string, maxArgs+1)},
		"many env":   {Version: Version, Env: make([]string, maxEnv+1)},
		"long term":  {Version: Version, Term: strings.Repeat("x", 65)},
		"nul in cwd": {Version: Version, Cwd: "/a\x00"},
	}
	for name, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	var r Request
	if err := (Frame{Type: TypeRequest, Data: []byte(`{"version":1,"sudo":true}`)}).Decode(&r); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func FuzzReadFrame(f *testing.F) {
	f.Add([]byte{TypeStdin, 0, 0, 0, 3, 'a', 'b', 'c'})
	f.Add([]byte{TypeRequest, 0, 0, 0, 2, '{', '}'})
	f.Fuzz(func(t *testing.T, b []byte) {
		fr, err := ReadFrame(bytes.NewReader(b))
		if err == nil {
			if len(fr.Data) > MaxFrame {
				t.Fatal("frame over the limit accepted")
			}
			var r Request
			if fr.Decode(&r) == nil {
				r.Validate()
			}
		}
	})
}
