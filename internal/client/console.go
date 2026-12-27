package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/coder/websocket"
)

// Console is an open connection to an instance's serial console.
type Console struct{ ws *websocket.Conn }

// ConsoleEnded is returned by Console.Read when the console closes. Reason says why in words
// ("the instance stopped"); it is empty when the client itself hung up.
type ConsoleEnded struct{ Reason string }

func (e *ConsoleEnded) Error() string {
	if e.Reason == "" {
		return "console closed"
	}
	return "console closed: " + e.Reason
}

// Console connects to the serial console of a running instance. With history the first output is
// what the guest printed recently (the boot log).
func (c *Client) Console(ctx context.Context, name string, history bool) (*Console, error) {
	u := fmt.Sprintf("ws://baryon/v1/instances/%s/console?history=%t", url.PathEscape(name), history)
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: c.http, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			defer resp.Body.Close()
			return nil, decodeError(resp)
		}
		return nil, connError(err)
	}
	ws.SetReadLimit(1 << 20)
	return &Console{ws: ws}, nil
}

// Read returns the next piece of console output, or *ConsoleEnded.
func (c *Console) Read(ctx context.Context) ([]byte, error) {
	_, data, err := c.ws.Read(ctx)
	if err != nil {
		var ce websocket.CloseError
		if errors.As(err, &ce) {
			return nil, &ConsoleEnded{Reason: ce.Reason}
		}
		return nil, err
	}
	return data, nil
}

// Write sends keystrokes to the guest.
func (c *Console) Write(ctx context.Context, b []byte) error {
	return c.ws.Write(ctx, websocket.MessageBinary, b)
}

// Close hangs up. The instance keeps running.
func (c *Console) Close() { c.ws.Close(websocket.StatusNormalClosure, "") }
