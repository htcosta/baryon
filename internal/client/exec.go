package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"github.com/htcosta/baryon/internal/agent"
)

// Exec opens a connection to the guest agent of a running instance, through the daemon. What
// travels over it are agent frames: pass the result to agent.Run. With wait the daemon keeps
// trying for that long while the guest boots; the zero value tries once.
//
// ctx must outlive the session: ending it closes the connection.
func (c *Client) Exec(ctx context.Context, name string, wait time.Duration) (*agent.WSConn, error) {
	u := fmt.Sprintf("ws://baryon/v1/instances/%s/exec", url.PathEscape(name))
	if wait > 0 {
		u += "?wait=" + url.QueryEscape(wait.String())
	}
	// Dial's context bounds the handshake, which includes the daemon waiting for the agent.
	dctx, cancel := context.WithTimeout(ctx, wait+30*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPClient: c.http, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			defer resp.Body.Close()
			return nil, decodeError(resp)
		}
		return nil, connError(err)
	}
	return agent.NewWSConn(ctx, ws), nil
}
