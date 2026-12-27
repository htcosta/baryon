package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// IO connects a running command to the caller's streams.
type IO struct {
	Stdin   io.Reader     // nil: the command sees end of input at once (not for a terminal)
	Stdout  io.Writer     // for a terminal this is the whole output
	Stderr  io.Writer     // nil discards
	Resize  <-chan Resize // new terminal sizes; nil for none
	Signals <-chan string // signal names to deliver, from Signals(); nil for none
}

// RemoteError is a failure the agent reported: the command could not be run.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return "guest agent: " + e.Msg }

// ErrConnectionLost means the connection ended before the command's exit status arrived.
var ErrConnectionLost = errors.New("connection to the guest agent was lost before the command finished")

// Run asks the agent on fc to run a command and relays its streams until it exits. It closes fc.
// It does not wait for a Stdin reader that is blocked: cancel ctx and let the process exit.
func Run(ctx context.Context, fc FrameConn, req Request, streams IO) (Exit, error) {
	defer fc.Close()
	req.Version = Version
	if err := req.Validate(); err != nil {
		return Exit{}, err
	}
	f, err := NewFrame(TypeRequest, req)
	if err != nil {
		return Exit{}, err
	}
	if err := fc.WriteFrame(f); err != nil {
		return Exit{}, fmt.Errorf("send request: %w", err)
	}

	stop := context.AfterFunc(ctx, func() { fc.Close() }) // unblocks the read below
	defer stop()

	var wg sync.WaitGroup
	done := make(chan struct{})
	win := newWindow()
	defer func() { close(done); win.close(); wg.Wait() }()

	if streams.Stdin != nil {
		go sendStdin(fc, streams.Stdin, win) // may block in Read for good, so it is not waited for
	} else if !req.TTY {
		go fc.WriteFrame(Frame{Type: TypeStdinEOF}) // not inline: a peer that answers at once must not find us stuck writing
	}
	if streams.Resize != nil || streams.Signals != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case r, ok := <-streams.Resize:
					if !ok {
						streams.Resize = nil
						continue
					}
					if f, err := NewFrame(TypeResize, r); err == nil {
						fc.WriteFrame(f)
					}
				case s, ok := <-streams.Signals:
					if !ok {
						streams.Signals = nil
						continue
					}
					if f, err := NewFrame(TypeSignal, Signal{Name: s}); err == nil {
						fc.WriteFrame(f)
					}
				case <-done:
					return
				}
			}
		}()
	}

	for {
		f, err := fc.ReadFrame()
		if err != nil {
			if ctx.Err() != nil {
				return Exit{}, ctx.Err()
			}
			if reason, ok := CloseReason(err); ok && reason != "" {
				return Exit{}, fmt.Errorf("%w: %s", ErrConnectionLost, reason)
			}
			return Exit{}, ErrConnectionLost
		}
		switch f.Type {
		case TypeStdout:
			if streams.Stdout != nil {
				_, _ = streams.Stdout.Write(f.Data)
			}
		case TypeStderr:
			if streams.Stderr != nil {
				_, _ = streams.Stderr.Write(f.Data)
			}
		case TypeStdinAck:
			if len(f.Data) == 4 {
				win.add(int(binary.BigEndian.Uint32(f.Data)))
			}
		case TypeExit:
			var e Exit
			if err := f.Decode(&e); err != nil {
				return Exit{}, err
			}
			return e, nil
		case TypeError:
			return Exit{}, &RemoteError{Msg: string(f.Data)}
		default:
			return Exit{}, fmt.Errorf("guest agent sent an unexpected frame (type %d)", f.Type)
		}
	}
}

// window is the host's stdin credit: how many more bytes it may send before the agent has
// acknowledged some.
type window struct {
	mu     sync.Mutex
	cond   *sync.Cond
	n      int
	closed bool
}

func newWindow() *window {
	w := &window{n: StdinWindow}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// take waits for credit and takes up to max bytes of it; 0 means the window was closed.
func (w *window) take(max int) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.n == 0 && !w.closed {
		w.cond.Wait()
	}
	if w.closed {
		return 0
	}
	k := min(max, w.n)
	w.n -= k
	return k
}

func (w *window) add(n int) {
	w.mu.Lock()
	w.n += n
	w.mu.Unlock()
	w.cond.Broadcast()
}

func (w *window) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.cond.Broadcast()
}

func sendStdin(fc FrameConn, r io.Reader, w *window) {
	buf := make([]byte, outputChunk)
	for {
		n, err := r.Read(buf)
		for off := 0; off < n; {
			k := w.take(n - off)
			if k == 0 || fc.WriteFrame(Frame{Type: TypeStdin, Data: append([]byte(nil), buf[off:off+k]...)}) != nil {
				return
			}
			off += k
		}
		if err != nil {
			fc.WriteFrame(Frame{Type: TypeStdinEOF})
			return
		}
	}
}
