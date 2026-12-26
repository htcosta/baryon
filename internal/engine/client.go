// Package engine is a small client for the Docker-compatible API of Podman and Docker. It uses
// only the standard library: the official client drags in a tree of modules that fails bunk's
// dependency policy, and the part of the API bunk needs is small.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// apiVersion is the API version bunk speaks. Docker 20.10+ and Podman 3+ (compat API) accept it.
const apiVersion = "v1.41"

// Errors by HTTP status.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

// Error is an error answer from the engine.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("engine: %s (HTTP %d)", e.Message, e.Status) }

func (e *Error) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Status == http.StatusNotFound
	case ErrConflict:
		return e.Status == http.StatusConflict
	}
	return false
}

// Client talks to one engine over its unix socket.
type Client struct {
	socket string
	http   *http.Client
}

// New returns a client for the engine listening on a unix socket path.
func New(socket string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
		DisableCompression: true,
	}
	return &Client{socket: socket, http: &http.Client{Transport: tr}}
}

// Socket is the path of the socket this client uses.
func (c *Client) Socket() string { return c.socket }

// Detect returns a client for the first endpoint (unix:///absolute/path) whose socket exists and
// answers a ping, so a stale socket file does not hide a working engine further down the list.
func Detect(ctx context.Context, endpoints []string) (*Client, error) {
	var tried []string
	for _, e := range endpoints {
		path, ok := strings.CutPrefix(e, "unix://")
		if !ok {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			tried = append(tried, fmt.Sprintf("%s (%v)", e, errors.Unwrap(err)))
			continue
		}
		c := New(path)
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := c.Ping(pctx)
		cancel()
		if err == nil {
			return c, nil
		}
		tried = append(tried, fmt.Sprintf("%s (%v)", e, err))
	}
	if len(tried) == 0 {
		return nil, errors.New("no container engine configured")
	}
	return nil, fmt.Errorf("no container engine answered: %s", strings.Join(tried, "; "))
}

// Ping checks that the engine answers.
func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/_ping", nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	return nil
}

// Version describes the engine.
type Version struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Platform   struct {
		Name string `json:"Name"`
	} `json:"Platform"`
}

// Version asks which engine this is; Podman's compat API says so in the platform name.
func (c *Client) Version(ctx context.Context) (*Version, error) {
	var v Version
	return &v, c.json(ctx, http.MethodGet, "/version", nil, nil, &v)
}

// do sends a request and returns the response if its status is a success; any other status
// becomes an *Error with the engine's message.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://engine"
	if path != "/_ping" {
		u += "/" + apiVersion
	}
	u += path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("container engine at %s: %w", c.socket, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotModified {
		return resp, nil
	}
	defer resp.Body.Close()
	return nil, decodeError(resp)
}

func decodeError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := strings.TrimSpace(string(b))
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		msg = e.Message
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &Error{Status: resp.StatusCode, Message: msg}
}

// json performs a request and decodes a JSON answer into out (nil to ignore the body).
func (c *Client) json(ctx context.Context, method, path string, query url.Values, body, out any) error {
	resp, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("engine: reading the answer to %s %s: %w", method, path, err)
	}
	return nil
}
