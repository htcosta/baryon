// Package podman is a small client for Podman's API (Podman is the only container engine bunk supports). It uses
// only the standard library: the official client drags in a tree of modules that fails bunk's
// dependency policy, and the part of the API bunk needs is small.
package podman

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

// apiVersion is the API version bunk speaks. Podman 3+ (compat API) accepts it.
const apiVersion = "v1.41"

// Errors by HTTP status.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

// Error is an error answer from Podman.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("podman: %s (HTTP %d)", e.Message, e.Status) }

func (e *Error) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Status == http.StatusNotFound
	case ErrConflict:
		return e.Status == http.StatusConflict
	}
	return false
}

// Client talks to one Podman over its unix socket.
type Client struct {
	socket string
	http   *http.Client
}

// New returns a client for Podman listening on a unix socket path.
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

// DefaultSocket is where Podman's API socket is when none is configured: the system one for root, the user's own for anybody else
// (rootless Podman, started with `systemctl --user enable --now podman.socket`).
func DefaultSocket() string {
	if os.Geteuid() == 0 {
		return "/run/podman/podman.sock"
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/run/user/%d", os.Geteuid())
	}
	return dir + "/podman/podman.sock"
}

// Connect returns a client for Podman's socket (unix:///absolute/path; empty means DefaultSocket) once it answers a ping and says it
// is Podman. Anything else behind that socket, Docker above all, is refused with a message that says so.
func Connect(ctx context.Context, socket string) (*Client, error) {
	if socket == "" {
		socket = "unix://" + DefaultSocket()
	}
	path, ok := strings.CutPrefix(socket, "unix://")
	if !ok || !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("podman.socket %q must be unix:///absolute/path", socket)
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("Podman's socket %s is not there (%v): start it with systemctl enable --now podman.socket (systemctl --user for a user)", socket, errors.Unwrap(err))
	}
	c := New(path)
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.Ping(pctx); err != nil {
		return nil, fmt.Errorf("Podman's socket %s does not answer: %w", socket, err)
	}
	v, err := c.Version(pctx)
	if err != nil {
		return nil, fmt.Errorf("Podman's socket %s: %w", socket, err)
	}
	if !strings.Contains(strings.ToLower(v.Platform.Name), "podman") {
		return nil, fmt.Errorf("the socket %s is %q, not Podman (Docker is not supported)", socket, v.Platform.Name)
	}
	return c, nil
}

// Ping checks that Podman answers.
func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/_ping", nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	return nil
}

// Version describes Podman.
type Version struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Platform   struct {
		Name string `json:"Name"`
	} `json:"Platform"`
}

// Version asks which Podman this is; Podman's compat API says so in the platform name.
func (c *Client) Version(ctx context.Context) (*Version, error) {
	var v Version
	return &v, c.json(ctx, http.MethodGet, "/version", nil, nil, &v)
}

// do sends a request and returns the response if its status is a success; any other status
// becomes an *Error with Podman's message.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://podman"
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
		return nil, fmt.Errorf("Podman at %s: %w", c.socket, err)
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
		return fmt.Errorf("podman: reading the answer to %s %s: %w", method, path, err)
	}
	return nil
}
