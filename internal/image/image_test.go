package image

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/htcosta/baryon/internal/config"
)

func fakeQcow2() []byte {
	return append([]byte{'Q', 'F', 'I', 0xfb}, []byte(strings.Repeat("golden", 1000))...)
}

type upstream struct {
	srv       *httptest.Server
	diskHits  atomic.Int32
	disk      []byte
	checksums string
}

// newUpstream serves /a.qcow2 and /SUMS; the checksum list can be replaced per test.
func newUpstream(t *testing.T, disk []byte, sums func(file string, disk []byte) string) *upstream {
	t.Helper()
	u := &upstream{disk: disk, checksums: sums("a.qcow2", disk)}
	mux := http.NewServeMux()
	mux.HandleFunc("/a.qcow2", func(w http.ResponseWriter, r *http.Request) {
		u.diskHits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(u.disk)))
		w.Write(u.disk)
	})
	mux.HandleFunc("/SUMS", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, u.checksums) })
	u.srv = httptest.NewTLSServer(mux)
	t.Cleanup(u.srv.Close)
	return u
}

func gnuSHA512(file string, disk []byte) string {
	return fmt.Sprintf("%x  %s\n", sha512.Sum512(disk), file)
}

func (u *upstream) source(typ string) config.ImageSource {
	return config.ImageSource{Name: "test-img", URL: u.srv.URL + "/a.qcow2", ChecksumURL: u.srv.URL + "/SUMS", ChecksumType: typ}
}

func TestPullStoresVerifiedImage(t *testing.T) {
	up := newUpstream(t, fakeQcow2(), gnuSHA512)
	st := &Store{Root: t.TempDir()}

	var last, total int64
	m, err := st.Pull(context.Background(), up.source("sha512"), PullOptions{
		HTTP:     up.srv.Client(),
		Progress: func(d, tot int64) { last, total = d, tot },
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Size != int64(len(up.disk)) || last != m.Size || total != m.Size {
		t.Errorf("size=%d progress=%d/%d, want %d", m.Size, last, total, len(up.disk))
	}
	disk := filepath.Join(st.Root, "images", "test-img", m.Tag, "disk.qcow2")
	fi, err := os.Stat(disk)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o444 {
		t.Errorf("golden image mode = %v, want 0444", fi.Mode().Perm())
	}
	if m.Tag != m.Checksum[:12] {
		t.Errorf("tag %q is not the checksum prefix", m.Tag)
	}

	got, meta, err := st.Disk("test-img")
	if err != nil || got != disk || meta.Checksum != m.Checksum {
		t.Errorf("Disk() = %q, %+v, %v", got, meta, err)
	}
	// Nothing but the finished image may remain in the cache.
	if left, _ := os.ReadDir(filepath.Join(st.Root, "cache")); len(left) != 0 {
		t.Errorf("cache not clean: %v", left)
	}
}

func TestPullIsIdempotent(t *testing.T) {
	up := newUpstream(t, fakeQcow2(), gnuSHA512)
	st := &Store{Root: t.TempDir()}
	opt := PullOptions{HTTP: up.srv.Client()}
	if _, err := st.Pull(context.Background(), up.source("sha512"), opt); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pull(context.Background(), up.source("sha512"), opt); err != nil {
		t.Fatal(err)
	}
	if n := up.diskHits.Load(); n != 1 {
		t.Errorf("disk downloaded %d times, want 1", n)
	}
	if all, _ := st.List(); len(all) != 1 {
		t.Errorf("List() = %d images, want 1", len(all))
	}
}

func TestPullRejectsBadDownloads(t *testing.T) {
	bad := func(file string, disk []byte) string { return gnuSHA512(file, []byte("something else")) }
	notQcow := func(file string, disk []byte) string { return gnuSHA512(file, disk) }
	tests := []struct {
		name string
		disk []byte
		sums func(string, []byte) string
		want string
	}{
		{"checksum mismatch", fakeQcow2(), bad, "checksum mismatch"},
		{"not a qcow2", []byte("<html>302 moved</html>"), notQcow, "bad magic"},
		{"no entry for file", fakeQcow2(), func(string, []byte) string { return gnuSHA512("other.qcow2", nil) }, "no sha512 checksum"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t, tc.disk, tc.sums)
			st := &Store{Root: t.TempDir()}
			_, err := st.Pull(context.Background(), up.source("sha512"), PullOptions{HTTP: up.srv.Client()})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if all, _ := st.List(); len(all) != 0 {
				t.Errorf("a rejected image was stored: %v", all)
			}
			if left, _ := os.ReadDir(filepath.Join(st.Root, "cache")); len(left) != 0 {
				t.Errorf("partial download left behind: %v", left)
			}
		})
	}
}

func TestPullHTTPError(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	src := config.ImageSource{Name: "x", URL: srv.URL + "/a.qcow2", ChecksumURL: srv.URL + "/SUMS", ChecksumType: "sha256"}
	_, err := (&Store{Root: t.TempDir()}).Pull(context.Background(), src, PullOptions{HTTP: srv.Client()})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want a 404", err)
	}
}

func TestPullCanceled(t *testing.T) {
	up := newUpstream(t, fakeQcow2(), gnuSHA512)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&Store{Root: t.TempDir()}).Pull(ctx, up.source("sha512"), PullOptions{HTTP: up.srv.Client()}); err == nil {
		t.Fatal("expected an error for a canceled context")
	}
}

func TestRedirectToPlainHTTPIsRefused(t *testing.T) {
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	srv := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
	defer srv.Close()
	src := config.ImageSource{Name: "x", URL: srv.URL + "/a.qcow2", ChecksumURL: srv.URL + "/SUMS", ChecksumType: "sha256"}
	client := srv.Client()
	client.CheckRedirect = checkRedirect
	_, err := (&Store{Root: t.TempDir()}).Pull(context.Background(), src, PullOptions{HTTP: client})
	if err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("err = %v, want refusal of the http redirect", err)
	}
}

func TestPullHandlesShortReads(t *testing.T) {
	// A network may hand over the first bytes in tiny chunks; the magic check must not care.
	h := sha256.Sum256(fakeQcow2())
	pw := &progressWriter{w: discardAt{}, h: sha256.New(), total: -1}
	if _, err := io.Copy(pw, iotest.OneByteReader(strings.NewReader(string(fakeQcow2())))); err != nil {
		t.Fatal(err)
	}
	if !pw.isQcow2() || fmt.Sprintf("%x", pw.h.Sum(nil)) != fmt.Sprintf("%x", h) {
		t.Errorf("magic=%v hash mismatch", pw.isQcow2())
	}
}

type discardAt struct{}

func (discardAt) WriteAt(b []byte, _ int64) (int, error) { return len(b), nil }

func TestListNewestFirstAndSkipsJunk(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	if all, err := st.List(); err != nil || all != nil {
		t.Fatalf("empty store: %v, %v", all, err)
	}
	if _, _, err := st.Disk("nope"); err == nil || !strings.Contains(err.Error(), "bn image pull nope") {
		t.Errorf("Disk(missing) err = %v", err)
	}
	if err := os.MkdirAll(filepath.Join(st.Root, "images", "junk", "half"), 0o755); err != nil {
		t.Fatal(err)
	}
	if all, err := st.List(); err != nil || len(all) != 0 {
		t.Errorf("junk dir listed: %v, %v", all, err)
	}
}

// qemuImgDouble is a qemu-img that prints the given JSON whatever it is asked.
func qemuImgDouble(t *testing.T, json string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat <<'EOF'\n"+json+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// A checksum says the file is what the server published, not that it is safe: a qcow2 header can name any file of this
// host as its backing file, and the daemon that opens it runs as root.
func TestPullRefusesAQcow2ThatNamesAFileOfTheHost(t *testing.T) {
	for name, json := range map[string]string{
		"backing file":       `{"format":"qcow2","full-backing-filename":"/etc/shadow","backing-filename":"/etc/shadow"}`,
		"external data file": `{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/var/lib/baryon/x"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			up := newUpstream(t, fakeQcow2(), gnuSHA512)
			st := &Store{Root: t.TempDir()}
			_, err := st.Pull(context.Background(), up.source("sha512"), PullOptions{HTTP: up.srv.Client(), QemuImg: qemuImgDouble(t, json)})
			if err == nil || !strings.Contains(err.Error(), "will not open") {
				t.Fatalf("want a refusal, got %v", err)
			}
			if _, _, err := st.Disk("test-img"); err == nil {
				t.Error("the refused image was stored")
			}
			if left, _ := os.ReadDir(filepath.Join(st.Root, "cache")); len(left) != 0 {
				t.Errorf("the refused download was kept: %v", left)
			}
		})
	}
}

func TestPullKeepsASelfContainedQcow2(t *testing.T) {
	up := newUpstream(t, fakeQcow2(), gnuSHA512)
	st := &Store{Root: t.TempDir()}
	if _, err := st.Pull(context.Background(), up.source("sha512"), PullOptions{HTTP: up.srv.Client(), QemuImg: qemuImgDouble(t, `{"format":"qcow2","virtual-size":1}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Disk("test-img"); err != nil {
		t.Error(err)
	}
}
