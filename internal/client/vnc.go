package client

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"github.com/htcosta/bunk/internal/vnc"
)

// VNC opens the graphical console of a running VM as a byte stream: the RFB protocol, ready for a
// VNC viewer. Closing the connection ends the session; the instance keeps running. ctx must
// outlive the session.
func (c *Client) VNC(ctx context.Context, name string) (net.Conn, error) {
	u := "ws://bunk/v1/instances/" + url.PathEscape(name) + "/vnc"
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: c.http, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			defer resp.Body.Close()
			return nil, decodeError(resp)
		}
		return nil, connError(err)
	}
	ws.SetReadLimit(1 << 20)
	return websocket.NetConn(ctx, ws, websocket.MessageBinary), nil
}

// OpenVNCWeb asks the daemon for a browser session on a VM's graphical console. The returned URL
// works in a browser on the daemon's host only. ttl is how long it stays open; zero is the daemon's default.
func (c *Client) OpenVNCWeb(ctx context.Context, name string, ttl time.Duration) (*vnc.WebSession, error) {
	path := "/v1/instances/" + url.PathEscape(name) + "/vnc/web"
	if ttl > 0 {
		path += "?ttl=" + url.QueryEscape(ttl.String())
	}
	var out vnc.WebSession
	if err := c.do(ctx, http.MethodPost, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
