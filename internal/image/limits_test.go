package image

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func partFiles(t *testing.T, st *Store) []os.DirEntry {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(st.Root, "cache"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return es
}

// A server that announces an enormous image is refused before a byte is written, and the refusal is not retried.
func TestAnImageThatSaysItIsOverTheLimitIsRefusedAtOnce(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, nil)
	st := &Store{Root: t.TempDir()}
	opt := f.opts()
	opt.MaxSize = int64(len(disk)) - 1
	_, err := st.Pull(context.Background(), f.source(), opt)
	if err == nil || !strings.Contains(err.Error(), "over the limit") {
		t.Fatalf("want a refusal that names the limit, got %v", err)
	}
	if f.requests() != 1 {
		t.Errorf("%d image requests: an image over the limit is not retried", f.requests())
	}
	for _, e := range partFiles(t, st) {
		if strings.HasSuffix(e.Name(), ".part") {
			if fi, _ := e.Info(); fi.Size() > 0 {
				t.Errorf("%s holds %d bytes of a refused image", e.Name(), fi.Size())
			}
		}
	}
}

// A server that does not say how long the image is (chunked) and never stops: the bytes written are bounded.
func TestABodyThatNeverEndsIsStoppedAtTheLimitAndNothingIsKept(t *testing.T) {
	disk := bigQcow2()
	const limit = 100_000
	f := newFlaky(t, disk, func(_ int, w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusOK)
		chunk := append([]byte{'Q', 'F', 'I', 0xfb}, make([]byte, 4092)...)
		for i := 0; i < 10_000; i++ { // 40 MB if nobody stops it
			if _, err := w.Write(chunk); err != nil {
				return true
			}
		}
		return true
	})
	st := &Store{Root: t.TempDir()}
	opt := f.opts()
	opt.MaxSize = limit
	_, err := st.Pull(context.Background(), f.source(), opt)
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("want an error about the limit, got %v", err)
	}
	if f.requests() != 1 {
		t.Errorf("%d image requests: going over the limit is not retried", f.requests())
	}
	for _, e := range partFiles(t, st) {
		if fi, _ := e.Info(); fi != nil && fi.Size() > 0 {
			t.Errorf("%s keeps %d bytes of an image that went over the limit", e.Name(), fi.Size())
		}
	}
}

func TestAnImageExactlyAtTheLimitIsAccepted(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, nil)
	st := &Store{Root: t.TempDir()}
	opt := f.opts()
	opt.MaxSize = int64(len(disk))
	if _, err := st.Pull(context.Background(), f.source(), opt); err != nil {
		t.Fatalf("an image of exactly the limit: %v", err)
	}
}

// A server that answers, sends a few bytes and then says nothing: the attempt ends, and it is an ordinary transient error,
// so the retry resumes from what arrived.
func TestAConnectionThatGoesQuietIsGivenUpAndResumed(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n != 1 {
			return false
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(disk)))
		w.WriteHeader(http.StatusOK)
		w.Write(disk[:1000])
		w.(http.Flusher).Flush()
		select { // quiet until the client gives up
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
		return true
	})
	st := &Store{Root: t.TempDir()}
	opt := f.opts()
	opt.IdleTimeout = 150 * time.Millisecond
	start := time.Now()
	if _, err := st.Pull(context.Background(), f.source(), opt); err != nil {
		t.Fatalf("%v\nlog:\n%s", err, f.logged())
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s: the quiet connection was not given up", d)
	}
	if !strings.Contains(f.logged(), "stalled") || !strings.Contains(f.logged(), "resuming at") {
		t.Errorf("the log must say it stalled and then resumed:\n%s", f.logged())
	}
	if !equalBytes(storedDisk(t, st), disk) {
		t.Error("the stored image differs from the upstream image")
	}
}

func equalBytes(a, b []byte) bool { return string(a) == string(b) }

// A slow but steady download is not cut off: the timeout is for silence, not for the whole transfer.
func TestASlowButSteadyDownloadIsNotCutOff(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(_ int, w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Length", strconv.Itoa(len(disk)))
		w.WriteHeader(http.StatusOK)
		const parts = 6
		step := len(disk)/parts + 1
		for off := 0; off < len(disk); off += step {
			w.Write(disk[off:min(off+step, len(disk))])
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond) // 360 ms in all, each pause well under the idle timeout
		}
		return true
	})
	st := &Store{Root: t.TempDir()}
	opt := f.opts()
	opt.IdleTimeout = 250 * time.Millisecond
	if _, err := st.Pull(context.Background(), f.source(), opt); err != nil {
		t.Fatalf("%v\nlog:\n%s", err, f.logged())
	}
	if f.requests() != 1 {
		t.Errorf("%d requests: a steady download needs no retry", f.requests())
	}
}

func TestCapReaderFailsRatherThanTruncating(t *testing.T) {
	c := &capReader{r: strings.NewReader("0123456789"), left: 4}
	b, err := io.ReadAll(c)
	var over *sizeError
	if !errors.As(err, &over) || string(b) != "0123" {
		t.Errorf("got %q, %v: want the first 4 bytes and a size error", b, err)
	}
	c = &capReader{r: strings.NewReader("0123"), left: 4}
	if b, err := io.ReadAll(c); err != nil || string(b) != "0123" {
		t.Errorf("a body of exactly the limit: %q, %v", b, err)
	}
}
