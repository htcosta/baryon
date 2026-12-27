package image

import (
	"bytes"
	"context"
	"crypto/sha512"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/config"
)

func bigQcow2() []byte {
	return append([]byte{'Q', 'F', 'I', 0xfb}, bytes.Repeat([]byte("golden"), 10000)...)
}

// flaky serves the image like a real mirror (range requests included) unless the
// per-request hook takes over; n is the 1-based number of the request for the image.
type flaky struct {
	srv  *httptest.Server
	disk []byte

	mu     sync.Mutex
	ranges []string // Range header of every image request ("" when absent)
	logs   []string
}

func newFlaky(t *testing.T, disk []byte, hook func(n int, w http.ResponseWriter, r *http.Request) bool) *flaky {
	t.Helper()
	f := &flaky{disk: disk}
	mux := http.NewServeMux()
	mux.HandleFunc("/a.qcow2", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.ranges = append(f.ranges, r.Header.Get("Range"))
		n := len(f.ranges)
		f.mu.Unlock()
		if hook != nil && hook(n, w, r) {
			return
		}
		http.ServeContent(w, r, "a.qcow2", time.Time{}, bytes.NewReader(disk))
	})
	mux.HandleFunc("/SUMS", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, gnuSHA512("a.qcow2", disk)) })
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *flaky) source() config.ImageSource {
	return config.ImageSource{Name: "test-img", URL: f.srv.URL + "/a.qcow2", ChecksumURL: f.srv.URL + "/SUMS", ChecksumType: "sha512"}
}

func (f *flaky) requests() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.ranges) }

func (f *flaky) opts() PullOptions {
	return PullOptions{
		HTTP:    f.srv.Client(),
		Backoff: func(int) time.Duration { return 0 },
		Logf: func(format string, a ...any) {
			f.mu.Lock()
			f.logs = append(f.logs, fmt.Sprintf(format, a...))
			f.mu.Unlock()
		},
	}
}

func (f *flaky) logged() string { f.mu.Lock(); defer f.mu.Unlock(); return strings.Join(f.logs, "\n") }

// dropAfter sends the headers for the whole image and k bytes, then kills the connection.
func dropAfter(k int, disk []byte) func(int, http.ResponseWriter, *http.Request) bool {
	return func(_ int, w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Length", strconv.Itoa(len(disk)))
		w.WriteHeader(http.StatusOK)
		w.Write(disk[:k])
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
		return true
	}
}

func partPath(st *Store, disk []byte) string {
	sum := fmt.Sprintf("%x", sha512.Sum512(disk))
	return filepath.Join(st.Root, "cache", "test-img-"+sum[:12]+".part")
}

func storedDisk(t *testing.T, st *Store) []byte {
	t.Helper()
	p, _, err := st.Disk("test-img")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestResumesAfterDroppedConnection(t *testing.T) {
	disk := bigQcow2()
	var once sync.Once
	var drop func(int, http.ResponseWriter, *http.Request) bool = dropAfter(len(disk)/3, disk)
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		handled := false
		once.Do(func() { handled = drop(n, w, r) })
		return handled
	})
	st := &Store{Root: t.TempDir()}
	if _, err := st.Pull(context.Background(), f.source(), f.opts()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedDisk(t, st), disk) {
		t.Fatal("stored image differs from the upstream image")
	}
	if f.requests() != 2 {
		t.Fatalf("%d image requests, want 2", f.requests())
	}
	if r := f.ranges[1]; !strings.HasPrefix(r, "bytes=") || r == "bytes=0-" || !strings.HasSuffix(r, "-") {
		t.Errorf("second request Range = %q, want a resume offset", r)
	}
	if !strings.Contains(f.logged(), "resuming at") || !strings.Contains(f.logged(), "retrying in") {
		t.Errorf("log does not mention the retry and the resume:\n%s", f.logged())
	}
}

func TestResumesAcrossInvocations(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			return dropAfter(len(disk)/2, disk)(n, w, r)
		}
		return false
	})
	st := &Store{Root: t.TempDir()}
	opt := f.opts()
	opt.MaxAttempts = 1
	if _, err := st.Pull(context.Background(), f.source(), opt); err == nil {
		t.Fatal("first pull should fail")
	}
	fi, err := os.Stat(partPath(st, disk))
	if err != nil || fi.Size() == 0 {
		t.Fatalf("the partial download was not kept: %v", err)
	}

	if _, err := st.Pull(context.Background(), f.source(), f.opts()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedDisk(t, st), disk) {
		t.Fatal("stored image differs")
	}
	if got := f.ranges[1]; got != fmt.Sprintf("bytes=%d-", fi.Size()) {
		t.Errorf("second pull Range = %q, want it to continue at %d", got, fi.Size())
	}
	if _, err := os.Stat(partPath(st, disk)); !os.IsNotExist(err) {
		t.Errorf("part file left behind after success: %v", err)
	}
}

func TestRestartsWhenServerIgnoresRange(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			return dropAfter(len(disk)/3, disk)(n, w, r)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(disk))) // always the whole file, whatever Range says
		w.Write(disk)
		return true
	})
	st := &Store{Root: t.TempDir()}
	if _, err := st.Pull(context.Background(), f.source(), f.opts()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedDisk(t, st), disk) {
		t.Fatal("stored image differs: a restart must not append to the old prefix")
	}
	if f.ranges[1] == "" || !strings.Contains(f.logged(), "restarting") {
		t.Errorf("ranges=%v log=%q", f.ranges, f.logged())
	}
}

func TestCorruptPartIsRestartedFromScratch(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, nil)
	st := &Store{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(st.Root, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Right magic, wrong content: the resumed download can only fail the checksum.
	bad := append(append([]byte{}, disk[:4]...), bytes.Repeat([]byte("X"), 1000)...)
	if err := os.WriteFile(partPath(st, disk), bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pull(context.Background(), f.source(), f.opts()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedDisk(t, st), disk) {
		t.Fatal("stored image differs")
	}
	if f.requests() != 2 || f.ranges[0] == "" || f.ranges[1] != "" {
		t.Errorf("ranges = %q, want a range request first and a full request after", f.ranges)
	}
}

func TestCompletePartNeedsNoDownload(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, nil)
	st := &Store{Root: t.TempDir()}
	os.MkdirAll(filepath.Join(st.Root, "cache"), 0o755)
	if err := os.WriteFile(partPath(st, disk), disk, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pull(context.Background(), f.source(), f.opts()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedDisk(t, st), disk) || f.requests() != 1 {
		t.Errorf("requests = %d, want a single (416) probe", f.requests())
	}
}

func TestRetriesServerErrorsWithBackoff(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n <= 2 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	var waits []int
	opt := f.opts()
	opt.Backoff = func(attempt int) time.Duration { waits = append(waits, attempt); return 0 }
	st := &Store{Root: t.TempDir()}
	if _, err := st.Pull(context.Background(), f.source(), opt); err != nil {
		t.Fatal(err)
	}
	if f.requests() != 3 || fmt.Sprint(waits) != "[1 2]" {
		t.Errorf("requests=%d backoff attempts=%v, want 3 and [1 2]", f.requests(), waits)
	}
}

func TestDoesNotRetryPermanentErrors(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		http.NotFound(w, r)
		return true
	})
	st := &Store{Root: t.TempDir()}
	_, err := st.Pull(context.Background(), f.source(), f.opts())
	if err == nil || !strings.Contains(err.Error(), "404") || f.requests() != 1 {
		t.Fatalf("err=%v requests=%d, want a single request and a 404", err, f.requests())
	}
}

func TestGivesUpAfterMaxAttemptsAndKeepsPart(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, func(n int, w http.ResponseWriter, r *http.Request) bool {
		return dropAfter(len(disk)/4, disk)(n, w, r)
	})
	opt := f.opts()
	opt.MaxAttempts = 3
	st := &Store{Root: t.TempDir()}
	_, err := st.Pull(context.Background(), f.source(), opt)
	if err == nil || !strings.Contains(err.Error(), "giving up after 3 attempts") || f.requests() != 3 {
		t.Fatalf("err=%v requests=%d", err, f.requests())
	}
	if fi, err := os.Stat(partPath(st, disk)); err != nil || fi.Size() == 0 {
		t.Errorf("progress was thrown away: %v", err)
	}
	if all, _ := st.List(); len(all) != 0 {
		t.Errorf("an incomplete image was stored: %v", all)
	}
}

func TestConcurrentPullOfSameImageIsRefused(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, nil)
	st := &Store{Root: t.TempDir()}
	os.MkdirAll(filepath.Join(st.Root, "cache"), 0o755)
	held, err := os.OpenFile(partPath(st, disk), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	_, err = st.Pull(context.Background(), f.source(), f.opts())
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("err = %v", err)
	}
	if f.requests() != 0 {
		t.Error("the refused pull must not download anything")
	}
}

func TestCancelDuringBackoffReturnsPromptly(t *testing.T) {
	f := newFlaky(t, bigQcow2(), func(n int, w http.ResponseWriter, r *http.Request) bool {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return true
	})
	opt := f.opts()
	opt.Backoff = func(int) time.Duration { return time.Hour }
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := (&Store{Root: t.TempDir()}).Pull(ctx, f.source(), opt)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestStalePartsAreRemoved(t *testing.T) {
	disk := bigQcow2()
	f := newFlaky(t, disk, nil)
	st := &Store{Root: t.TempDir()}
	cache := filepath.Join(st.Root, "cache")
	os.MkdirAll(cache, 0o755)
	old, fresh := filepath.Join(cache, "old-aaaaaaaaaaaa.part"), filepath.Join(cache, "new-bbbbbbbbbbbb.part")
	for _, p := range []string{old, fresh} {
		os.WriteFile(p, []byte("x"), 0o644)
	}
	week := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(old, week, week)
	if _, err := st.Pull(context.Background(), f.source(), f.opts()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("a part untouched for 8 days should be removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a recent part of another image must be kept")
	}
}

func TestTransient(t *testing.T) {
	status := func(c int) error { return &statusError{"u", c, strconv.Itoa(c)} }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"500", status(500), true}, {"503", status(503), true}, {"429", status(429), true}, {"408", status(408), true},
		{"404", status(404), false}, {"403", status(403), false}, {"401", status(401), false},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"wrapped EOF", fmt.Errorf("download: %w", io.ErrUnexpectedEOF), true},
		{"permanent", &permanentError{io.EOF}, false},
		{"integrity", &integrityError{io.EOF}, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
	} {
		if got := transient(tc.err); got != tc.want {
			t.Errorf("%s: transient = %v, want %v", tc.name, got, tc.want)
		}
	}
}
