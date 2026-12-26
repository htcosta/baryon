// Package qmp is a small client for the QEMU Machine Protocol: line-delimited JSON over a
// unix socket. It supports commands with arguments and results, and asynchronous events.
package qmp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// maxQueuedEvents bounds memory when nobody reads Events(); the oldest events are dropped.
const maxQueuedEvents = 4096

// Event is an asynchronous notification from QEMU, such as SHUTDOWN or RESET.
type Event struct {
	Name      string
	Data      json.RawMessage
	Timestamp time.Time
}

// Error is an error reply from QEMU.
type Error struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

func (e *Error) Error() string { return fmt.Sprintf("qmp: %s: %s", e.Class, e.Desc) }

// ErrClosed is returned for commands issued on, or interrupted by, a closed connection.
var ErrClosed = errors.New("qmp: connection closed")

type message struct {
	Return    json.RawMessage `json:"return"`
	Error     *Error          `json:"error"`
	ID        *uint64         `json:"id"`
	Event     string          `json:"event"`
	Data      json.RawMessage `json:"data"`
	Timestamp struct {
		Seconds      int64 `json:"seconds"`
		Microseconds int64 `json:"microseconds"`
	} `json:"timestamp"`
	QMP *struct {
		Version struct {
			QEMU struct{ Major, Minor, Micro int } `json:"qemu"`
		} `json:"version"`
	} `json:"QMP"`
}

type response struct {
	result json.RawMessage
	err    error
}

// Client is a connection to one QEMU monitor. It is safe for concurrent use.
type Client struct {
	conn net.Conn
	enc  *json.Encoder
	wmu  sync.Mutex // serializes writes

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan response
	err     error // why the connection ended; set once, before done is closed

	// Version is the QEMU version from the greeting, e.g. "11.1.4".
	Version string

	done chan struct{}
	stop chan struct{} // closed by Close; releases the event pump
	once sync.Once

	qmu     sync.Mutex
	queue   []Event
	dropped int
	qcond   *sync.Cond
	events  chan Event
}

// Dial connects to a QMP unix socket and negotiates capabilities.
func Dial(ctx context.Context, socket string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	c, err := New(ctx, conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// New runs the QMP handshake on conn and starts reading. The Client owns conn from here on.
func New(ctx context.Context, conn net.Conn) (*Client, error) {
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	// Abort a blocked handshake read/write if ctx is canceled.
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })

	dec := json.NewDecoder(conn)
	enc := json.NewEncoder(conn)
	version, err := handshake(dec, enc)
	if !stop() || ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err != nil {
		// The conn deadline can fire an instant before ctx reports its own expiry.
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, fmt.Errorf("qmp: handshake: %w", context.DeadlineExceeded)
		}
		return nil, err
	}
	conn.SetDeadline(time.Time{})

	c := &Client{
		conn:    conn,
		enc:     enc,
		pending: map[uint64]chan response{},
		Version: version,
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
		events:  make(chan Event),
	}
	c.qcond = sync.NewCond(&c.qmu)
	go c.pump()
	go c.readLoop(dec)
	return c, nil
}

func handshake(dec *json.Decoder, enc *json.Encoder) (string, error) {
	var greeting message
	if err := dec.Decode(&greeting); err != nil {
		return "", fmt.Errorf("qmp: read greeting: %w", err)
	}
	if greeting.QMP == nil {
		return "", errors.New("qmp: no greeting from server (not a QMP socket?)")
	}
	if err := enc.Encode(map[string]any{"execute": "qmp_capabilities"}); err != nil {
		return "", fmt.Errorf("qmp: negotiate: %w", err)
	}
	var reply message
	if err := dec.Decode(&reply); err != nil {
		return "", fmt.Errorf("qmp: negotiate: %w", err)
	}
	if reply.Error != nil {
		return "", fmt.Errorf("qmp: negotiate: %w", reply.Error)
	}
	v := greeting.QMP.Version.QEMU
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Micro), nil
}

// Events returns the event stream. It is closed after the connection ends and every
// queued event has been delivered, so a SHUTDOWN sent right before QEMU exits is not lost.
func (c *Client) Events() <-chan Event { return c.events }

// Dropped reports how many events were discarded because nobody was reading Events().
func (c *Client) Dropped() int {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	return c.dropped
}

// Done is closed when the connection has ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended, or nil while it is open.
func (c *Client) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close closes the connection. Events that were not yet read are discarded.
func (c *Client) Close() error {
	c.once.Do(func() {
		close(c.stop)
		c.qmu.Lock()
		c.qcond.Broadcast()
		c.qmu.Unlock()
	})
	return c.conn.Close()
}

// Execute runs a QMP command. args (optional) is marshaled as the command's arguments;
// the "return" value is unmarshaled into result if result is non-nil.
// A QEMU error reply is returned as *Error.
func (c *Client) Execute(ctx context.Context, cmd string, args, result any) error {
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return ErrClosed
	default:
	}
	c.nextID++
	id := c.nextID
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	req := map[string]any{"execute": cmd, "id": id}
	if args != nil {
		req["arguments"] = args
	}
	c.wmu.Lock()
	err := c.enc.Encode(req)
	c.wmu.Unlock()
	if err != nil {
		c.forget(id)
		return fmt.Errorf("qmp: %s: %w", cmd, err)
	}

	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if result != nil {
			if err := json.Unmarshal(r.result, result); err != nil {
				return fmt.Errorf("qmp: %s: decode result: %w", cmd, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.forget(id)
		return ctx.Err()
	case <-c.done:
		// The reply may have arrived just before the connection ended.
		select {
		case r := <-ch:
			if r.err != nil {
				return r.err
			}
			if result != nil {
				return json.Unmarshal(r.result, result)
			}
			return nil
		default:
		}
		return ErrClosed
	}
}

func (c *Client) forget(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Client) readLoop(dec *json.Decoder) {
	var err error
	for {
		var m message
		if err = dec.Decode(&m); err != nil {
			break
		}
		switch {
		case m.Event != "":
			c.push(Event{Name: m.Event, Data: m.Data, Timestamp: time.Unix(m.Timestamp.Seconds, m.Timestamp.Microseconds*1000)})
		case m.ID != nil:
			c.mu.Lock()
			ch, ok := c.pending[*m.ID]
			delete(c.pending, *m.ID)
			c.mu.Unlock()
			if !ok {
				continue // the caller gave up (context canceled)
			}
			if m.Error != nil {
				ch <- response{err: m.Error}
			} else {
				ch <- response{result: m.Return}
			}
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		err = ErrClosed
	}
	c.mu.Lock()
	c.err = err
	close(c.done)
	c.mu.Unlock()
	c.qmu.Lock()
	c.qcond.Broadcast()
	c.qmu.Unlock()
}

func (c *Client) push(e Event) {
	c.qmu.Lock()
	if len(c.queue) >= maxQueuedEvents {
		c.queue = c.queue[1:]
		c.dropped++
	}
	c.queue = append(c.queue, e)
	c.qcond.Signal()
	c.qmu.Unlock()
}

// pump moves queued events to the events channel, so a slow reader never blocks replies.
func (c *Client) pump() {
	defer close(c.events)
	for {
		c.qmu.Lock()
		for len(c.queue) == 0 {
			select {
			case <-c.done:
				c.qmu.Unlock()
				return
			case <-c.stop:
				c.qmu.Unlock()
				return
			default:
			}
			c.qcond.Wait()
		}
		e := c.queue[0]
		c.queue = c.queue[1:]
		c.qmu.Unlock()
		select {
		case c.events <- e:
		case <-c.stop:
			return
		}
	}
}
