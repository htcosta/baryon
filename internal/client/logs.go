package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/htcosta/baryon/internal/agent"
)

// Logs copies a container's output to stdout and stderr (nil discards a stream). With follow it
// keeps going until the container stops or ctx ends; tail limits it to the last n lines (negative
// for all).
func (c *Client) Logs(ctx context.Context, name string, follow bool, tail int, stdout, stderr io.Writer) error {
	q := url.Values{}
	if follow {
		q.Set("follow", "true")
	}
	if tail >= 0 {
		q.Set("tail", strconv.Itoa(tail))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://baryon/v1/instances/"+url.PathEscape(name)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return connError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	br := bufio.NewReader(resp.Body)
	for {
		f, err := agent.ReadFrame(br)
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("reading logs: %w", err)
		}
		w := stdout
		if f.Type == agent.TypeStderr {
			w = stderr
		}
		if w != nil {
			if _, err := w.Write(f.Data); err != nil {
				return err
			}
		}
	}
}
