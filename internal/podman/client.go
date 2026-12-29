// Package podman is a small client for Podman's API (Podman is the only container engine baryon supports). It uses
// only the standard library: the official client drags in a tree of modules that fails baryon's
// dependency policy, and the part of the API baryon needs is small.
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
	"strconv"
	"strings"
	"time"
)

// MinVersion is the oldest Podman baryon works with, and the only API it speaks is that Podman's own (libpod). Its routes carry the
// version in the path (/v6.2.0/libpod/containers/json): all but the ping only exist that way. baryon asks for the version it is
// written for, the minimum, which every newer Podman still serves. See docs/podman-api.md.
const MinVersion = "6.2.0"

// libpodPath puts the version into a path of the libpod tree (/libpod/...). The ping is the one route that exists without it, and
// is how the version is found out before any other is used.
func libpodPath(path string) string {
	if path == "/libpod/_ping" {
		return path
	}
	if rest, ok := strings.CutPrefix(path, "/libpod/"); ok {
		return "/v" + MinVersion + "/libpod/" + rest
	}
	return path
}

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

// Connect returns a client for Podman's socket (unix:///absolute/path; empty means DefaultSocket) once it answers a ping that says it
// is Podman, of a version baryon works with. Anything else behind that socket, Docker above all, is refused with a message that says so.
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
	have, err := c.Ping(pctx)
	if err != nil {
		return nil, fmt.Errorf("Podman's socket %s does not answer: %w", socket, err)
	}
	if have == "" { // only a Podman sends this header
		return nil, fmt.Errorf("the socket %s is not Podman (Docker is not supported)", socket)
	}
	if !VersionAtLeast(have, MinVersion) {
		return nil, fmt.Errorf("Podman %s at %s is older than %s, the oldest baryon supports", have, socket, MinVersion)
	}
	return c, nil
}

// VersionAtLeast reports whether version (MAJOR.MINOR.PATCH, anything after a dash ignored) is at least min. A version that does not
// parse is not.
func VersionAtLeast(version, min string) bool {
	parse := func(s string) (v [3]int, ok bool) {
		s, _, _ = strings.Cut(strings.TrimPrefix(s, "v"), "-")
		parts := strings.Split(s, ".")
		if len(parts) < 2 || len(parts) > 3 {
			return v, false
		}
		for i, p := range parts {
			n, err := strconv.Atoi(p)
			if err != nil || n < 0 {
				return v, false
			}
			v[i] = n
		}
		return v, true
	}
	a, ok1 := parse(version)
	b, ok2 := parse(min)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

// Ping checks that Podman answers and returns the version it says it is (the header Libpod-API-Version, which Podman alone sends: empty
// from anything else).
func (c *Client) Ping(ctx context.Context) (libpodVersion string, err error) {
	resp, err := c.do(ctx, http.MethodGet, "/libpod/_ping", nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	return resp.Header.Get("Libpod-API-Version"), nil
}

// Version describes Podman.
type Version struct {
	Version    string `json:"Version"`
	Components []struct {
		Name    string `json:"Name"`
		Version string `json:"Version"`
	} `json:"Components"`
}

// Version asks which Podman this is.
func (c *Client) Version(ctx context.Context) (*Version, error) {
	var v Version
	return &v, c.json(ctx, http.MethodGet, "/libpod/version", nil, nil, &v)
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
	u := "http://podman" + libpodPath(path)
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
	var e struct { // Podman's error model: {"cause", "message", "response"}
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
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("podman: reading the answer to %s %s: %w", method, path, err)
	}
	return nil
}
