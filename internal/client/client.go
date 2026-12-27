// Package client talks to the baryon daemon over its unix socket.
package client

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
	"strings"
	"time"

	"github.com/htcosta/baryon/internal/api"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/vm"
)

// Error is an error reply from the daemon.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// Client is a connection to the daemon. Create it with New.
type Client struct {
	http *http.Client
}

// New returns a client for the daemon listening on the given unix socket.
func New(socket string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &Client{http: &http.Client{Transport: tr}}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://baryon"+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return connError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func decodeError(resp *http.Response) error {
	var eb api.ErrorBody
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&eb); err != nil || eb.Error == "" {
		return &Error{Status: resp.StatusCode, Message: resp.Status}
	}
	return &Error{Status: resp.StatusCode, Message: eb.Error}
}

// UnreachableError is a socket nobody answers on: no daemon, or one this user may not talk to.
type UnreachableError struct{ Err error }

func (e *UnreachableError) Error() string {
	return "cannot reach the baryon daemon (is it running?): " + e.Err.Error()
}
func (e *UnreachableError) Unwrap() error { return e.Err }

// connError explains the most common failure: no daemon behind the socket.
func connError(err error) error {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return &UnreachableError{Err: err}
	}
	return err
}

// Version returns the daemon's version.
func (c *Client) Version(ctx context.Context) (string, error) {
	var v struct {
		Version string `json:"version"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/version", nil, &v)
	return v.Version, err
}

// List returns all instances.
func (c *Client) List(ctx context.Context) ([]*vm.Info, error) {
	var out []*vm.Info
	err := c.do(ctx, http.MethodGet, "/v1/instances", nil, &out)
	return out, err
}

// Stats takes one reading of every instance's resource use.
func (c *Client) Stats(ctx context.Context) ([]vm.Stat, error) {
	var out []vm.Stat
	err := c.do(ctx, http.MethodGet, "/v1/stats", nil, &out)
	return out, err
}

// Update makes an existing instance match spec (see vm.Manager.Update). With dryRun it only reports.
func (c *Client) Update(ctx context.Context, spec instance.Spec, dryRun bool) (*vm.UpdateResult, error) {
	path := "/v1/instances/" + url.PathEscape(spec.Name)
	if dryRun {
		path += "?dry_run=true"
	}
	var out vm.UpdateResult
	if err := c.do(ctx, http.MethodPut, path, spec, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Networks returns the configured networks and whether they are up.
func (c *Client) Networks(ctx context.Context) ([]network.Status, error) {
	var out []network.Status
	err := c.do(ctx, http.MethodGet, "/v1/networks", nil, &out)
	return out, err
}

// Get returns one instance.
func (c *Client) Get(ctx context.Context, name string) (*vm.Info, error) {
	var out vm.Info
	if err := c.do(ctx, http.MethodGet, "/v1/instances/"+url.PathEscape(name), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Create creates an instance.
func (c *Client) Create(ctx context.Context, spec instance.Spec) (*vm.Info, error) {
	var out vm.Info
	if err := c.do(ctx, http.MethodPost, "/v1/instances", spec, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Start boots an instance.
func (c *Client) Start(ctx context.Context, name string) (*vm.Info, error) {
	var out vm.Info
	if err := c.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(name)+"/start", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Stop shuts an instance down; with force it is killed at once. It reports whether the guest
// had to be killed because it ignored the shutdown request.
func (c *Client) Stop(ctx context.Context, name string, force bool) (killed bool, err error) {
	var out api.StopResult
	err = c.do(ctx, http.MethodPost, fmt.Sprintf("/v1/instances/%s/stop?force=%t", url.PathEscape(name), force), nil, &out)
	return out.Killed, err
}

// Delete removes a stopped instance.
func (c *Client) Delete(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/instances/"+url.PathEscape(name), nil, nil)
}

// Events streams instance events until ctx is canceled or the daemon goes away. The channel
// is closed when the stream ends; Err then says why.
func (c *Client) Events(ctx context.Context) (*Stream, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://baryon/v1/events", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, connError(err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, decodeError(resp)
	}
	s := &Stream{C: make(chan vm.Event, 16), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer close(s.C)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue // comments (heartbeats) and blank separators
			}
			var e vm.Event
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				s.err = fmt.Errorf("bad event %q: %w", data, err)
				return
			}
			select {
			case s.C <- e:
			case <-ctx.Done():
				return
			}
		}
		if err := sc.Err(); err != nil && ctx.Err() == nil {
			s.err = err
		}
	}()
	return s, nil
}

// Stream is a stream of events.
type Stream struct {
	C    chan vm.Event
	done chan struct{}
	err  error
}

// Err returns why the stream ended, after C is closed. It is nil for a normal end.
func (s *Stream) Err() error { <-s.done; return s.err }

// WaitReady is a helper for callers that start a daemon: it polls until the API answers.
func (c *Client) WaitReady(ctx context.Context, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if _, err := c.Version(ctx); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("the daemon did not come up in time")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Snapshots lists an instance's snapshots.
func (c *Client) Snapshots(ctx context.Context, name string) ([]vm.Snapshot, error) {
	var out []vm.Snapshot
	err := c.do(ctx, http.MethodGet, "/v1/instances/"+url.PathEscape(name)+"/snapshots", nil, &out)
	return out, err
}

// SnapshotCreate takes a snapshot; of a running guest it holds the memory too.
func (c *Client) SnapshotCreate(ctx context.Context, name, snap, comment string) (*vm.Snapshot, error) {
	var out vm.Snapshot
	err := c.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(name)+"/snapshots", api.SnapshotRequest{Name: snap, Comment: comment}, &out)
	return &out, err
}

// SnapshotRestore takes an instance back to a snapshot.
func (c *Client) SnapshotRestore(ctx context.Context, name, snap string, diskOnly bool) error {
	return c.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(name)+"/snapshots/"+url.PathEscape(snap)+"/restore", api.RestoreRequest{DiskOnly: diskOnly}, nil)
}

// SnapshotDelete removes a snapshot.
func (c *Client) SnapshotDelete(ctx context.Context, name, snap string) error {
	return c.do(ctx, http.MethodDelete, "/v1/instances/"+url.PathEscape(name)+"/snapshots/"+url.PathEscape(snap), nil, nil)
}

// AttachISO puts an ISO (an absolute path on the daemon's host) in a VM's CD-ROM drive.
func (c *Client) AttachISO(ctx context.Context, name, path string) (*vm.Info, error) {
	var out vm.Info
	err := c.do(ctx, http.MethodPut, "/v1/instances/"+url.PathEscape(name)+"/iso", api.ISORequest{Path: path}, &out)
	return &out, err
}

// EjectISO takes the ISO out of a VM's CD-ROM drive.
func (c *Client) EjectISO(ctx context.Context, name string) (*vm.Info, error) {
	var out vm.Info
	err := c.do(ctx, http.MethodDelete, "/v1/instances/"+url.PathEscape(name)+"/iso", nil, &out)
	return &out, err
}
