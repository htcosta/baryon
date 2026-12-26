package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"syscall"
	"time"

	"github.com/htcosta/bunk/internal/agent"
)

const (
	requestTimeout = 10 * time.Second
	exitTimeout    = 10 * time.Second
	outputChunk    = 32 << 10
)

// ServeExec answers one agent-protocol session on fc by running the command in a container
// through the engine, the way the guest agent does in a VM: so `bunk exec` is the same for both.
// It closes fc when done.
//
// Differences from the agent in a VM: signals sent by the client are ignored (the engine has no
// way to signal an exec'd process), and a command still running when the client leaves keeps
// running in the container.
func (c *Client) ServeExec(ctx context.Context, container string, fc agent.FrameConn) {
	defer fc.Close()
	fail := func(format string, a ...any) {
		fc.WriteFrame(agent.Frame{Type: agent.TypeError, Data: []byte(fmt.Sprintf(format, a...))})
	}

	t := time.AfterFunc(requestTimeout, func() { fc.Close() })
	f, err := fc.ReadFrame()
	if !t.Stop() || err != nil {
		return
	}
	var req agent.Request
	if f.Type != agent.TypeRequest {
		fail("expected a request, got frame type %d", f.Type)
		return
	}
	if err := f.Decode(&req); err != nil {
		fail("bad request: %v", err)
		return
	}
	if err := req.Validate(); err != nil {
		fail("bad request: %v", err)
		return
	}
	argv := req.Argv
	if len(argv) == 0 {
		argv = []string{"/bin/sh"} // minimal images have no bash and no passwd to look a shell up in
	}
	env := req.Env
	if req.TTY && req.Term != "" {
		env = append(append([]string(nil), env...), "TERM="+req.Term)
	}
	ex, err := c.StartExec(ctx, container, ExecOptions{Cmd: argv, Env: env, WorkingDir: req.Cwd, User: req.User, TTY: req.TTY, Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		fail("%v", err)
		return
	}
	defer ex.Close()

	cmdDone := make(chan struct{}) // closed when the command's output has ended
	q := agent.NewStdinQueue()
	writerDone := make(chan struct{})
	go func() { // a command that does not read its stdin must not hold up resizes
		defer close(writerDone)
		broken := false
		for {
			it, ok := q.Pop()
			if !ok {
				break
			}
			if !broken {
				if _, err := ex.Stdin().Write(it.Data); err != nil {
					broken = true
				}
			}
			if it.Counted {
				q.Taken(len(it.Data))
				var ack [4]byte
				binary.BigEndian.PutUint32(ack[:], uint32(len(it.Data)))
				fc.WriteFrame(agent.Frame{Type: agent.TypeStdinAck, Data: ack[:]})
			}
		}
		if !req.TTY {
			ex.CloseStdin()
		}
	}()

	go func() { // the client's frames
		defer q.Close()
		// A client that goes away takes its command with it, as it does in a VM; the engine would leave it running.
		defer func() {
			select {
			case <-cmdDone:
			default:
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				ex.Signal(sctx, syscall.SIGHUP)
				cancel()
			}
		}()
		open := true
		for {
			f, err := fc.ReadFrame()
			if err != nil {
				return
			}
			switch f.Type {
			case agent.TypeStdin:
				if open && !q.Push(f.Data, true) {
					return // exceeded the window
				}
			case agent.TypeStdinEOF:
				if open {
					open = false
					if req.TTY {
						q.Push([]byte{0x04}, false)
					} else {
						q.Close()
					}
				}
			case agent.TypeResize:
				var r agent.Resize
				if req.TTY && f.Decode(&r) == nil && r.Rows > 0 && r.Cols > 0 {
					ex.Resize(ctx, r.Rows, r.Cols)
				}
			case agent.TypeSignal:
				var sg agent.Signal
				if f.Decode(&sg) == nil {
					if num, ok := signalNumbers[sg.Name]; ok {
						sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
						ex.Signal(sctx, num)
						cancel()
					}
				}
			default:
				return
			}
		}
	}()

	out := frameWriter{fc, agent.TypeStdout}
	errw := frameWriter{fc, agent.TypeStderr}
	ex.Copy(out, errw) // ends when the command's output does
	close(cmdDone)
	ectx, cancel := context.WithTimeout(ctx, exitTimeout)
	defer cancel()
	code, err := ex.ExitCode(ectx)
	if err != nil {
		fail("could not get the exit status: %v", err)
		return
	}
	if fr, err := agent.NewFrame(agent.TypeExit, agent.Exit{Code: code}); err == nil {
		fc.WriteFrame(fr)
	}
	// Give the client a moment to read the status before the connection closes.
	time.Sleep(50 * time.Millisecond)
}

// frameWriter turns a stream of bytes into output frames.
type frameWriter struct {
	fc agent.FrameConn
	t  byte
}

func (w frameWriter) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > outputChunk {
			chunk = chunk[:outputChunk]
		}
		if err := w.fc.WriteFrame(agent.Frame{Type: w.t, Data: append([]byte(nil), chunk...)}); err != nil {
			return n, err
		}
		n += len(chunk)
		p = p[len(chunk):]
	}
	return n, nil
}

var _ io.Writer = frameWriter{}

// signalNumbers are the signals a client may send, by the names the agent protocol uses.
var signalNumbers = map[string]syscall.Signal{
	"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "HUP": syscall.SIGHUP, "QUIT": syscall.SIGQUIT,
	"KILL": syscall.SIGKILL, "USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2,
}
