package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/htcosta/baryon/internal/config"
)

const (
	defaultAttempts    = 5
	defaultMaxSize     = 64 << 30 // far above any cloud image; a bound for a server that never stops, or a disk that fills
	defaultIdleTimeout = 2 * time.Minute
	checksumTimeout    = 2 * time.Minute // the whole checksum file, which is at most maxChecksumFile
)

func (o PullOptions) withDefaults() PullOptions {
	if o.HTTP == nil {
		o.HTTP = NewHTTPClient()
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = defaultAttempts
	}
	if o.Backoff == nil {
		o.Backoff = func(attempt int) time.Duration {
			return min(time.Second<<(attempt-1), 30*time.Second) // 1s, 2s, 4s, ... capped
		}
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.MaxSize <= 0 {
		o.MaxSize = defaultMaxSize
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = defaultIdleTimeout
	}
	return o
}

// permanentError marks a failure that retrying cannot fix.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// integrityError is a permanent failure that also means the downloaded bytes are bad.
type integrityError struct{ err error }

func (e *integrityError) Error() string { return e.err.Error() }
func (e *integrityError) Unwrap() error { return e.err }

// statusError is an unexpected HTTP status.
type statusError struct {
	url  string
	code int
	text string
}

func (e *statusError) Error() string { return fmt.Sprintf("GET %s: %s", e.url, e.text) }

// transient reports whether trying again could succeed.
func transient(err error) bool {
	var perm *permanentError
	var integ *integrityError
	var cert *tls.CertificateVerificationError
	if errors.As(err, &perm) || errors.As(err, &integ) || errors.As(err, &cert) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.code >= 500 || se.code == http.StatusRequestTimeout || se.code == http.StatusTooManyRequests
	}
	return true // network errors, truncated bodies, resets
}

// retry runs fn until it succeeds, fails permanently, or the attempts are used up.
func retry(ctx context.Context, opt PullOptions, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !transient(err) {
			return err
		}
		if attempt >= opt.MaxAttempts {
			return fmt.Errorf("giving up after %d attempts: %w", attempt, err)
		}
		wait := opt.Backoff(attempt)
		opt.Logf("%v; retrying in %s (attempt %d of %d)", err, wait.Round(time.Millisecond), attempt+1, opt.MaxAttempts)
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

func newHash(typ string) (hash.Hash, error) {
	switch typ {
	case "sha256":
		return sha256.New(), nil
	case "sha512":
		return sha512.New(), nil
	}
	return nil, &permanentError{fmt.Errorf("unsupported checksum type %q", typ)}
}

func get(ctx context.Context, client *http.Client, rawURL string, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &permanentError{err}
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

func fetchChecksum(ctx context.Context, client *http.Client, src config.ImageSource, file string) (string, error) {
	// A server that sends the file a byte at a time must not hold the pull for ever (the header timeout covers only the start).
	ctx, cancel := context.WithTimeout(ctx, checksumTimeout)
	defer cancel()
	resp, err := get(ctx, client, src.ChecksumURL, nil)
	if err != nil {
		return "", fmt.Errorf("fetch checksum: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch checksum: %w", &statusError{src.ChecksumURL, resp.StatusCode, resp.Status})
	}
	sum, err := ParseChecksum(io.LimitReader(resp.Body, maxChecksumFile), src.ChecksumType, file)
	if err != nil {
		return "", &permanentError{err}
	}
	return sum, nil
}

// downloadInto makes one attempt to fill f with the image. If f already holds a prefix of it
// (from an earlier attempt) the download continues from there; whatever it manages to write
// stays in f, so a failed attempt can be resumed. On success f holds the verified image.
func downloadInto(ctx context.Context, opt PullOptions, src config.ImageSource, f *os.File, want string) (int64, error) {
	h, err := newHash(src.ChecksumType)
	if err != nil {
		return 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	off := fi.Size()
	resumed := off > 0
	pw := &progressWriter{w: f, h: h, n: off, total: -1, fn: opt.Progress}
	reset := func() error {
		h.Reset()
		pw.n, pw.head, off, resumed = 0, nil, 0, false
		return f.Truncate(0)
	}

	if off > 0 { // re-hash what we already have
		if _, err := io.Copy(&headHasher{pw: pw}, io.NewSectionReader(f, 0, off)); err != nil {
			return 0, err
		}
	}
	hdr := map[string]string{}
	if off > 0 {
		hdr["Range"] = fmt.Sprintf("bytes=%d-", off)
	}
	// The attempt's own context lets the idle timer end a body that has stopped coming.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := get(ctx, opt.HTTP, src.URL, hdr)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", src.Name, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		if off > 0 { // the server ignored the range: start over
			opt.Logf("%s: server does not support resuming, restarting the download", src.Name)
			if err := reset(); err != nil {
				return 0, err
			}
		}
	case http.StatusPartialContent:
		start, ok := contentRangeStart(resp.Header.Get("Content-Range"))
		if !ok || start != off {
			if err := reset(); err != nil {
				return 0, err
			}
			return 0, fmt.Errorf("download %s: unexpected Content-Range %q, restarting", src.Name, resp.Header.Get("Content-Range"))
		}
		opt.Logf("%s: resuming at %s", src.Name, humanBytes(off))
	case http.StatusRequestedRangeNotSatisfiable:
		if off > 0 && hex.EncodeToString(h.Sum(nil)) == want && pw.isQcow2() {
			return off, nil // the part is already the whole, verified file
		}
		if err := reset(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("download %s: stale partial download, restarting", src.Name)
	default:
		return 0, fmt.Errorf("download %s: %w", src.Name, &statusError{src.URL, resp.StatusCode, resp.Status})
	}

	if resp.ContentLength >= 0 {
		pw.total = off + resp.ContentLength
		if pw.total > opt.MaxSize {
			return 0, &permanentError{fmt.Errorf("download %s: the server says the image is %s, over the limit of %s", src.Name, humanBytes(pw.total), humanBytes(opt.MaxSize))}
		}
	}
	if opt.Progress != nil && off > 0 {
		opt.Progress(off, pw.total)
	}
	body := newIdleReader(resp.Body, opt.IdleTimeout, cancel)
	defer body.stop()
	if _, err := io.Copy(pw, &capReader{r: body, left: opt.MaxSize - off}); err != nil {
		var over *sizeError
		switch {
		case errors.As(err, &over):
			_ = reset() // do not leave up to the limit's worth of bytes behind
			return 0, &permanentError{fmt.Errorf("download %s: more than the limit of %s was sent", src.Name, humanBytes(opt.MaxSize))}
		case body.idled.Load():
			return 0, fmt.Errorf("download %s: no data for %s: the connection is stalled", src.Name, opt.IdleTimeout)
		}
		return 0, fmt.Errorf("download %s: %w", src.Name, err)
	}

	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		prefixSuspect := resumed // reset() clears it
		if err := reset(); err != nil {
			return 0, err
		}
		err := fmt.Errorf("download %s: checksum mismatch: got %s, want %s", src.Name, got, want)
		if prefixSuspect {
			return 0, err // a corrupt prefix is possible: retry once from scratch
		}
		return 0, &integrityError{err}
	}
	if !pw.isQcow2() {
		return 0, &integrityError{fmt.Errorf("download %s: not a qcow2 file (bad magic)", src.Name)}
	}
	return pw.n, nil
}

// contentRangeStart parses the first byte of "bytes START-END/TOTAL".
func contentRangeStart(v string) (int64, bool) {
	rest, ok := strings.CutPrefix(v, "bytes ")
	if !ok {
		return 0, false
	}
	first, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(first, 10, 64)
	return n, err == nil
}

// headHasher feeds already-downloaded bytes into a progressWriter's hash and magic check
// without writing them again or reporting progress.
type headHasher struct{ pw *progressWriter }

func (h *headHasher) Write(b []byte) (int, error) {
	h.pw.observe(b)
	return len(b), nil
}

type progressWriter struct {
	w     io.WriterAt
	h     hash.Hash
	n     int64 // bytes in the file so far; also the next write offset
	total int64
	fn    func(done, total int64)
	head  []byte // first bytes of the stream, for the magic check
}

// observe hashes b and records the stream head, without writing.
func (p *progressWriter) observe(b []byte) {
	if need := len(qcow2Magic) - len(p.head); need > 0 {
		p.head = append(p.head, b[:min(need, len(b))]...)
	}
	p.h.Write(b)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.WriteAt(b, p.n)
	p.observe(b[:n])
	p.n += int64(n)
	if p.fn != nil {
		p.fn(p.n, p.total)
	}
	return n, err
}

func (p *progressWriter) isQcow2() bool { return bytes.Equal(p.head, qcow2Magic) }

func humanBytes(n int64) string {
	const mib = 1 << 20
	return fmt.Sprintf("%.1f MiB", float64(n)/mib)
}

// sizeError is a body that went on past the size limit.
type sizeError struct{}

func (*sizeError) Error() string { return "the download is over the size limit" }

// capReader reads at most left bytes, and fails (rather than reporting a clean end) when the source has more.
type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		var one [1]byte
		if n, _ := c.r.Read(one[:]); n > 0 {
			return 0, &sizeError{}
		}
		return 0, io.EOF
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// idleReader cancels the attempt when no data has arrived for the timeout: a connection that stays open and says nothing
// would otherwise hold the pull for ever, since the HTTP client's own timeouts cover only the headers.
type idleReader struct {
	r     io.Reader
	d     time.Duration
	t     *time.Timer
	idled atomic.Bool
}

func newIdleReader(r io.Reader, d time.Duration, cancel context.CancelFunc) *idleReader {
	ir := &idleReader{r: r, d: d}
	ir.t = time.AfterFunc(d, func() { ir.idled.Store(true); cancel() })
	return ir
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.t.Reset(i.d)
	}
	return n, err
}

func (i *idleReader) stop() { i.t.Stop() }
