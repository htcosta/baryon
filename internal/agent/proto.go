// Package agent is baryon's guest agent and the protocol the host speaks to it: running a command
// inside a guest, with or without a terminal. The agent is the baryon binary itself (bn agent),
// reached over virtio-vsock, so it works before the guest has a network.
//
// One connection carries one command. The host sends a Request, then input; the agent sends the
// command's output and finally its exit status. The same frames travel over the daemon's
// WebSocket to the CLI, so the daemon relays them without understanding the command.
package agent

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Version is the protocol version, carried in the Request. An agent refuses other versions, which
// is how an old agent in a long-lived guest is told apart from a broken one.
const Version = 1

// Port is the vsock port the agent listens on ("bary" in ASCII), chosen to stay clear of the
// well known ports other guest services use.
const Port = 0x62617279

// MaxFrame bounds a frame's payload. It keeps one chatty side from starving the other and
// bounds what a misbehaving peer can make the other side buffer.
const MaxFrame = 64 << 10

// StdinWindow is how many bytes of stdin the host may have sent that the command has not yet
// taken. The agent acknowledges what the command consumes (TypeStdinAck), so a command that does
// not read its input cannot make the agent buffer without limit, and signals and resizes,
// which are not counted, still get through.
const StdinWindow = 256 << 10

// Frame types. Host to agent: Request, Stdin, StdinEOF, Resize, Signal. Agent to host: Stdout,
// Stderr, Exit, Error, StdinAck.
const (
	TypeRequest byte = iota + 1
	TypeStdin
	TypeStdinEOF
	TypeResize
	TypeSignal
	TypeStdout
	TypeStderr
	TypeExit
	TypeError
	TypeStdinAck // payload: 4 bytes, big endian: how many stdin bytes the command has taken
)

// FromHost reports whether a frame of this type may be sent by the host side.
func FromHost(t byte) bool { return t >= TypeRequest && t <= TypeSignal }

// Frame is one message: a type and a payload.
type Frame struct {
	Type byte
	Data []byte
}

// FrameConn moves frames. Read and write may be used from different goroutines, but each of
// them from one goroutine at a time.
type FrameConn interface {
	ReadFrame() (Frame, error)
	WriteFrame(Frame) error
	Close() error
}

// ErrFrameTooLarge is returned for a frame beyond MaxFrame.
var ErrFrameTooLarge = errors.New("agent: frame too large")

// Request starts a command.
type Request struct {
	Version int      `json:"version"`
	Argv    []string `json:"argv,omitempty"` // empty runs the guest's login shell
	Env     []string `json:"env,omitempty"`  // KEY=value, added to a small default environment
	Cwd     string   `json:"cwd,omitempty"`  // absolute; empty uses the user's home
	User    string   `json:"user,omitempty"` // USER[:GROUP], names or numeric ids; empty runs as the agent's own user (root)
	TTY     bool     `json:"tty,omitempty"`  // run on a pseudo-terminal: stdout and stderr are then one stream
	Term    string   `json:"term,omitempty"` // $TERM for a terminal
	Rows    uint16   `json:"rows,omitempty"`
	Cols    uint16   `json:"cols,omitempty"`
}

// Limits on a Request, enforced by the agent. They are generous for real commands and small
// enough that a request cannot be used to exhaust the guest.
const (
	maxArgs     = 4096
	maxEnv      = 1024
	maxArgBytes = 256 << 10
)

// Validate checks a request the way the agent will, so the host can refuse early.
func (r *Request) Validate() error {
	if r.Version != Version {
		return fmt.Errorf("unsupported protocol version %d (this side speaks %d)", r.Version, Version)
	}
	if len(r.Argv) > maxArgs {
		return fmt.Errorf("too many arguments (%d, at most %d)", len(r.Argv), maxArgs)
	}
	if len(r.Env) > maxEnv {
		return fmt.Errorf("too many environment entries (%d, at most %d)", len(r.Env), maxEnv)
	}
	total := 0
	for _, a := range r.Argv {
		if strings.IndexByte(a, 0) >= 0 {
			return errors.New("an argument contains a NUL byte")
		}
		total += len(a) + 1
	}
	for _, e := range r.Env {
		k, _, ok := strings.Cut(e, "=")
		if !ok || k == "" || strings.IndexByte(e, 0) >= 0 {
			return fmt.Errorf("environment entry %q must be KEY=value", truncate(e, 40))
		}
		total += len(e) + 1
	}
	if total > maxArgBytes {
		return fmt.Errorf("arguments and environment are too large (%d bytes, at most %d)", total, maxArgBytes)
	}
	if len(r.Argv) > 0 && r.Argv[0] == "" {
		return errors.New("the command is empty")
	}
	if r.Cwd != "" && (r.Cwd[0] != '/' || strings.IndexByte(r.Cwd, 0) >= 0) {
		return fmt.Errorf("cwd must be an absolute path, got %q", truncate(r.Cwd, 40))
	}
	if err := validUser(r.User); err != nil {
		return err
	}
	if strings.ContainsAny(r.Term, "\x00\n") || len(r.Term) > 64 {
		return errors.New("term is not valid")
	}
	return nil
}

// validUser checks the USER[:GROUP] form without looking anything up.
func validUser(u string) error {
	if u == "" {
		return nil
	}
	if len(u) > 128 {
		return errors.New("user is too long")
	}
	name, group, hasGroup := strings.Cut(u, ":")
	for _, part := range []string{name, group} {
		if strings.ContainsAny(part, "\x00\n\r\t :") || (hasGroup && part == "") {
			return fmt.Errorf("user %q must be NAME or UID, optionally followed by :GROUP or :GID", truncate(u, 40))
		}
	}
	if name == "" {
		return fmt.Errorf("user %q must be NAME or UID, optionally followed by :GROUP or :GID", truncate(u, 40))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// Resize is the payload of a TypeResize frame.
type Resize struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

// Signal is the payload of a TypeSignal frame. Only the names in Signals are accepted.
type Signal struct {
	Name string `json:"name"`
}

// Exit is the payload of a TypeExit frame: how the command ended.
type Exit struct {
	Code   int    `json:"code"`             // the exit status; 128+n when a signal killed it
	Signal string `json:"signal,omitempty"` // name of the signal that killed it
}

// NewFrame builds a frame with a JSON payload.
func NewFrame(t byte, payload any) (Frame, error) {
	b, err := json.Marshal(payload)
	return Frame{Type: t, Data: b}, err
}

// Decode parses a frame's JSON payload strictly: unknown fields are an error.
func (f Frame) Decode(v any) error {
	dec := json.NewDecoder(strings.NewReader(string(f.Data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("frame type %d: %w", f.Type, err)
	}
	return nil
}

// Wire format on a byte stream: type (1 byte), payload length (4 bytes, big endian), payload.

// WriteFrame writes one frame to w. It is a single Write, so concurrent writers need a lock
// (StreamConn has one).
func WriteFrame(w io.Writer, f Frame) error {
	if len(f.Data) > MaxFrame {
		return ErrFrameTooLarge
	}
	buf := make([]byte, 5+len(f.Data))
	buf[0] = f.Type
	binary.BigEndian.PutUint32(buf[1:], uint32(len(f.Data)))
	copy(buf[5:], f.Data)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one frame from r. A clean end of stream before a frame is io.EOF; one in
// the middle of a frame is io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrame {
		return Frame{}, ErrFrameTooLarge
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return Frame{Type: hdr[0], Data: data}, nil
}

// StreamConn is a FrameConn over a byte stream such as a vsock connection.
type StreamConn struct {
	rwc io.ReadWriteCloser
	r   *bufio.Reader
	mu  sync.Mutex // serializes writers
}

// NewStreamConn wraps a stream.
func NewStreamConn(rwc io.ReadWriteCloser) *StreamConn {
	return &StreamConn{rwc: rwc, r: bufio.NewReaderSize(rwc, 2*MaxFrame)}
}

func (c *StreamConn) ReadFrame() (Frame, error) { return ReadFrame(c.r) }

func (c *StreamConn) WriteFrame(f Frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return WriteFrame(c.rwc, f)
}

func (c *StreamConn) Close() error { return c.rwc.Close() }

// Marshal and Unmarshal convert a frame to and from one message of a message-oriented
// transport such as a WebSocket: the type byte followed by the payload.

func (f Frame) Marshal() []byte {
	return append([]byte{f.Type}, f.Data...)
}

func Unmarshal(msg []byte) (Frame, error) {
	if len(msg) == 0 {
		return Frame{}, errors.New("agent: empty message")
	}
	if len(msg)-1 > MaxFrame {
		return Frame{}, ErrFrameTooLarge
	}
	return Frame{Type: msg[0], Data: msg[1:]}, nil
}
