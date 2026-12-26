package agent

import (
	"context"
	"errors"

	"github.com/coder/websocket"
)

// WSConn is a FrameConn over a WebSocket: one binary message per frame.
type WSConn struct {
	ws  *websocket.Conn
	ctx context.Context
}

// NewWSConn wraps an open WebSocket. ctx bounds every read and write: when it ends the
// connection is closed.
func NewWSConn(ctx context.Context, ws *websocket.Conn) *WSConn {
	ws.SetReadLimit(MaxFrame + 1)
	return &WSConn{ws: ws, ctx: ctx}
}

func (c *WSConn) ReadFrame() (Frame, error) {
	typ, data, err := c.ws.Read(c.ctx)
	if err != nil {
		return Frame{}, err
	}
	if typ != websocket.MessageBinary {
		return Frame{}, errors.New("agent: expected a binary message")
	}
	return Unmarshal(data)
}

func (c *WSConn) WriteFrame(f Frame) error {
	if len(f.Data) > MaxFrame {
		return ErrFrameTooLarge
	}
	return c.ws.Write(c.ctx, websocket.MessageBinary, f.Marshal())
}

// Close ends the connection normally.
func (c *WSConn) Close() error { return c.ws.Close(websocket.StatusNormalClosure, "") }

// CloseWith ends the connection with a status and a reason the other side can show.
func (c *WSConn) CloseWith(status websocket.StatusCode, reason string) error {
	if len(reason) > 120 { // a close frame holds 123 bytes
		reason = reason[:120]
	}
	return c.ws.Close(status, reason)
}

// CloseReason returns why a connection was closed by its peer, if it was.
func CloseReason(err error) (string, bool) {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Reason, true
	}
	return "", false
}
