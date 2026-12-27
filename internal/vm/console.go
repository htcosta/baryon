package vm

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	// historySize is how much recent console output a new viewer is shown: enough for a boot log.
	historySize = 256 << 10
	// viewerBacklog is how many chunks a viewer may fall behind before it is cut off. A viewer that
	// cannot keep up must not slow the guest or the other viewers.
	viewerBacklog  = 512
	serialDialTime = 5 * time.Second
)

// ErrConsoleClosed is the reason a console session ended because the instance stopped.
var ErrConsoleClosed = errors.New("the instance stopped")

// console owns the single connection QEMU's serial socket allows. It keeps the recent output
// and shares it with any number of viewers, so a boot can be watched from the start and a
// second `bn console` does not have to wait for the first.
type console struct {
	conn net.Conn
	log  *logFile // every byte is also kept on disk; nil when the log could not be opened

	wmu sync.Mutex // serialises writes to conn

	mu      sync.Mutex
	history []byte // the last historySize bytes
	viewers map[*ConsoleSession]struct{}
	closed  bool
	err     error // why it ended
}

// ConsoleViewer is what a viewer of the serial console can do; *ConsoleSession is the implementation.
type ConsoleViewer interface {
	Out() <-chan []byte // closed when the session ends
	Err() error         // why it ended
	Write([]byte) (int, error)
	Close()
}

// ConsoleSession is one viewer of an instance's serial console.
type ConsoleSession struct {
	out chan []byte
	c   *console
	err error
}

// Out delivers console output, history first. It is closed when the session ends; Err then
// says why (ErrConsoleClosed when the instance stopped, or the viewer was too slow).
func (s *ConsoleSession) Out() <-chan []byte { return s.out }

// Err explains why Output was closed.
func (s *ConsoleSession) Err() error {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return s.err
}

// Write sends input to the guest.
func (s *ConsoleSession) Write(b []byte) (int, error) { return s.c.write(b) }

// Close ends the session.
func (s *ConsoleSession) Close() {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.c.drop(s, nil)
}

// openConsole connects to the serial socket, which exists once QEMU has started.
func openConsole(socket string, log *logFile) (*console, error) {
	var conn net.Conn
	var err error
	for deadline := time.Now().Add(serialDialTime); ; {
		if conn, err = net.Dial("unix", socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("connect to the serial console: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	c := &console{conn: conn, log: log, viewers: map[*ConsoleSession]struct{}{}}
	go c.pump()
	return c, nil
}

// pump reads the guest's output until the connection ends (QEMU exited).
func (c *console) pump() {
	buf := make([]byte, 4096)
	for {
		n, err := c.conn.Read(buf)
		if n > 0 {
			if c.log != nil {
				_, _ = c.log.Write(buf[:n])
			}
			c.publish(append([]byte(nil), buf[:n]...))
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				err = ErrConsoleClosed
			}
			c.end(err)
			return
		}
	}
}

func (c *console) publish(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The buffer may hold up to twice the history, and is cut back in place when it does: trimming at every chunk copied the whole
	// history each time, a guest that prints fast cost the daemon a copy of 256 KiB per 4 KiB it printed.
	c.history = append(c.history, b...)
	if len(c.history) >= 2*historySize {
		n := copy(c.history, c.history[len(c.history)-historySize:])
		c.history = c.history[:n]
	}
	for s := range c.viewers {
		select {
		case s.out <- b:
		default:
			c.drop(s, errors.New("console viewer fell too far behind and was disconnected"))
		}
	}
}

// drop removes a viewer; the caller holds c.mu.
func (c *console) drop(s *ConsoleSession, why error) {
	if _, ok := c.viewers[s]; !ok {
		return
	}
	delete(c.viewers, s)
	s.err = why
	close(s.out)
}

// end closes every session and the connection.
func (c *console) end(why error) {
	c.mu.Lock()
	c.closed, c.err = true, why
	for s := range c.viewers {
		c.drop(s, why)
	}
	c.mu.Unlock()
	c.conn.Close()
	if c.log != nil {
		c.log.Close()
	}
}

func (c *console) write(b []byte) (int, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return 0, ErrConsoleClosed
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.conn.Write(b)
}

// recent is the last historySize bytes the guest printed; the caller holds c.mu.
func (c *console) recent() []byte {
	if len(c.history) > historySize {
		return c.history[len(c.history)-historySize:]
	}
	return c.history
}

// attach registers a viewer, replaying the history when asked. History and live output are
// joined under one lock, so nothing is lost or shown twice between them.
func (c *console) attach(history bool) (*ConsoleSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrConsoleClosed
	}
	out := make(chan []byte, viewerBacklog)
	s := &ConsoleSession{out: out, c: c}
	if recent := c.recent(); history && len(recent) > 0 {
		out <- append([]byte(nil), recent...)
	}
	c.viewers[s] = struct{}{}
	return s, nil
}

// Console attaches to the serial console of a running instance. With history the viewer first
// receives what the guest printed recently, e.g. the boot messages.
func (m *Manager) Console(name string, history bool) (*ConsoleSession, error) {
	m.mu.Lock()
	p, ok := m.running[name]
	m.mu.Unlock()
	if !ok {
		return nil, m.notRunning(name)
	}
	c := p.console.Load()
	if c == nil {
		return nil, fmt.Errorf("%w: %s is still starting", ErrNotRunning, name)
	}
	s, err := c.attach(history)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, name)
	}
	return s, nil
}
