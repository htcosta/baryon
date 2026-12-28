package podman

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Demux copies a multiplexed stream, as Podman sends the output of a container without a
// terminal, to stdout and stderr: each frame has an 8 byte header (stream, 3 unused bytes, big
// endian length). A nil writer discards that stream.
func Demux(r io.Reader, stdout, stderr io.Writer) error {
	var hdr [8]byte
	buf := make([]byte, 32<<10)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		n := int(binary.BigEndian.Uint32(hdr[4:]))
		dst := stdout
		if hdr[0] == 2 {
			dst = stderr
		}
		for n > 0 {
			chunk := buf
			if n < len(chunk) {
				chunk = chunk[:n]
			}
			m, err := io.ReadFull(r, chunk)
			if m > 0 && dst != nil {
				if _, werr := dst.Write(chunk[:m]); werr != nil {
					return werr
				}
			}
			if err != nil {
				return err
			}
			n -= m
		}
	}
}

// LogsOptions selects what Logs returns.
type LogsOptions struct {
	Follow bool
	Tail   int // lines from the end; negative for everything
}

// Logs copies a container's output to stdout and stderr. With Follow it returns when the
// container stops or ctx ends.
func (c *Client) Logs(ctx context.Context, id string, o LogsOptions, stdout, stderr io.Writer) error {
	q := url.Values{"stdout": {"true"}, "stderr": {"true"}, "follow": {strconv.FormatBool(o.Follow)}}
	if o.Tail >= 0 {
		q.Set("tail", strconv.Itoa(o.Tail))
	}
	resp, err := c.do(ctx, http.MethodGet, "/libpod/containers/"+url.PathEscape(id)+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// baryon never creates a container with a terminal, so the stream is always multiplexed.
	if err := Demux(resp.Body, stdout, stderr); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// Event is something that happened to a container, with Podman's own names: start, stop, died (the exit code is the attribute
// containerExitCode), remove, ...
type Event struct {
	Action     string            // start, stop, died, remove, ...
	ID         string            // container id
	Attributes map[string]string // labels, the container name and image
	At         time.Time         // when it happened, which can be long before it arrives here; zero if Podman did not say
}

// Events streams container events for containers that carry a label, until ctx ends or the
// Podman closes the stream (then the channel is closed).
func (c *Client) Events(ctx context.Context, label string) (<-chan Event, error) {
	f, _ := json.Marshal(map[string][]string{"type": {"container"}, "label": {label}})
	resp, err := c.do(ctx, http.MethodGet, "/libpod/events", url.Values{"filters": {string(f)}}, nil)
	if err != nil {
		return nil, err
	}
	out := make(chan Event, 16)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		dec := json.NewDecoder(bufio.NewReader(resp.Body))
		for {
			var e struct {
				Action string `json:"Action"`
				Actor  struct {
					ID         string            `json:"ID"`
					Attributes map[string]string `json:"Attributes"`
				} `json:"Actor"`
				TimeNano int64 `json:"timeNano"`
			}
			if err := dec.Decode(&e); err != nil {
				return
			}
			ev := Event{Action: e.Action, ID: e.Actor.ID, Attributes: e.Actor.Attributes}
			if e.TimeNano != 0 {
				ev.At = time.Unix(0, e.TimeNano)
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}
