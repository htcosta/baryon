package podman

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"syscall"
	"time"
)

// ExecOptions describes a command to run inside a running container.
type ExecOptions struct {
	Cmd        []string
	Env        []string
	WorkingDir string
	User       string // USER[:GROUP], as Podman takes it
	TTY        bool
	Rows, Cols uint16 // initial terminal size
}

// Exec is a command running in a container, with its streams attached.
type Exec struct {
	c    *Client
	id   string
	tty  bool
	conn net.Conn
	r    *bufio.Reader
}

// StartExec runs a command in a running container and attaches to it. Podman takes over
// the connection for the raw stream (an HTTP upgrade), so this does not use the http.Client.
func (c *Client) StartExec(ctx context.Context, container string, o ExecOptions) (*Exec, error) {
	var created struct {
		ID string `json:"Id"`
	}
	body := map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true,
		"Tty": o.TTY, "Cmd": o.Cmd, "Env": o.Env, "WorkingDir": o.WorkingDir,
	}
	if o.User != "" {
		body["User"] = o.User
	}
	if err := c.json(ctx, http.MethodPost, "/libpod/containers/"+url.PathEscape(container)+"/exec", nil, body, &created); err != nil {
		return nil, err
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, fmt.Errorf("Podman at %s: %w", c.socket, err)
	}
	payload, _ := json.Marshal(map[string]any{"Detach": false, "Tty": o.TTY})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://podman"+libpodPath("/libpod/exec/"+created.ID+"/start"), bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("Podman at %s: %w", c.socket, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		defer conn.Close()
		return nil, decodeError(resp)
	}
	e := &Exec{c: c, id: created.ID, tty: o.TTY, conn: conn, r: br}
	if o.TTY && o.Rows > 0 && o.Cols > 0 {
		_ = e.Resize(ctx, o.Rows, o.Cols)
	}
	return e, nil
}

// Stdin returns the writer for the command's standard input.
func (e *Exec) Stdin() io.Writer { return e.conn }

// CloseStdin signals end of input.
func (e *Exec) CloseStdin() {
	if uc, ok := e.conn.(*net.UnixConn); ok {
		uc.CloseWrite()
	}
}

// Copy relays the command's output until it ends: stdout and stderr separately, or everything
// to stdout for a terminal.
func (e *Exec) Copy(stdout, stderr io.Writer) error {
	if e.tty {
		_, err := io.Copy(stdout, e.r)
		return err
	}
	return Demux(e.r, stdout, stderr)
}

// Resize tells the command's terminal its size.
func (e *Exec) Resize(ctx context.Context, rows, cols uint16) error {
	q := url.Values{"h": {strconv.Itoa(int(rows))}, "w": {strconv.Itoa(int(cols))}}
	return e.c.json(ctx, http.MethodPost, "/libpod/exec/"+e.id+"/resize", q, nil, nil)
}

// ExitCode waits for the command to be reported as finished and returns its status.
func (e *Exec) ExitCode(ctx context.Context) (int, error) {
	for {
		var st struct {
			Running  bool `json:"Running"`
			ExitCode int  `json:"ExitCode"`
		}
		if err := e.c.json(ctx, http.MethodGet, "/libpod/exec/"+e.id+"/json", nil, nil, &st); err != nil {
			return 0, err
		}
		if !st.Running {
			return st.ExitCode, nil
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// Signal delivers a signal to the command: Podman's own exec kill, which signals the exec session's process (not what it started,
// which a terminal would reach through its foreground group). A command that has already ended is not an error.
func (e *Exec) Signal(ctx context.Context, sig syscall.Signal) error {
	err := e.c.json(ctx, http.MethodPost, "/libpod/exec/"+e.id+"/kill", url.Values{"signal": {strconv.Itoa(int(sig))}}, nil, nil)
	var pe *Error
	if errors.As(err, &pe) && pe.Status == http.StatusConflict { // the session is not running any more
		return nil
	}
	return err
}

// Close drops the connection. A command still running in the container keeps running until it is signalled.
func (e *Exec) Close() error {
	err := e.conn.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
