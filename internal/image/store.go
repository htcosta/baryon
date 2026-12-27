// Package image manages the golden image store: downloading, verifying and listing images.
package image

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/fsutil"
)

const (
	diskFile = "disk.qcow2"
	metaFile = "image.yaml"

	partMaxAge = 7 * 24 * time.Hour // an untouched partial download is abandoned after this

	maxChecksumFile = 1 << 20 // a checksum list is a few KB; refuse anything absurd
	maxRedirects    = 5
)

// ErrNotFound is returned when an image is not in the store.
var ErrNotFound = errors.New("image not found in store")

// qcow2Magic is the first four bytes of every qcow2 file.
var qcow2Magic = []byte{'Q', 'F', 'I', 0xfb}

// Meta is stored next to each image as image.yaml.
type Meta struct {
	Name         string    `yaml:"name"`
	Tag          string    `yaml:"tag"`
	SourceURL    string    `yaml:"source_url"`
	ChecksumType string    `yaml:"checksum_type"`
	Checksum     string    `yaml:"checksum"`
	Size         int64     `yaml:"size"`
	FetchedAt    time.Time `yaml:"fetched_at"`
	// Boot is the image's own kernel and initrd, taken out at import for microVMs. When that did not
	// work BootNote says why; an image imported before this existed has neither until it is pulled again.
	Boot     *Boot  `yaml:"boot,omitempty"`
	BootNote string `yaml:"boot_note,omitempty"`
}

// Store is the image store below <root>/images.
type Store struct {
	Root string
}

// PullOptions tunes Pull. The zero value uses NewHTTPClient, five attempts with
// exponential backoff, and reports nothing.
type PullOptions struct {
	HTTP        *http.Client
	Progress    func(done, total int64)          // total is -1 when unknown
	Logf        func(format string, args ...any) // retries and resumes; nil is silent
	QemuImg     string                           // qemu-img binary; when set, the kernel and initrd are taken out of the image for microVMs
	MaxAttempts int                              // per download; default 5
	Backoff     func(attempt int) time.Duration  // wait before retry number attempt (1-based)
	MaxSize     int64                            // refuse an image bigger than this many bytes; default 64 GiB
	IdleTimeout time.Duration                    // give up an attempt when no data arrives for this long; default 2 minutes
}

// NewHTTPClient returns a client that only follows https redirects.
func NewHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: tr, CheckRedirect: checkRedirect}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return &permanentError{fmt.Errorf("stopped after %d redirects", maxRedirects)}
	}
	if req.URL.Scheme != "https" {
		return &permanentError{fmt.Errorf("refusing redirect to non-https URL %s", req.URL.Redacted())}
	}
	return nil
}

func (s *Store) imagesDir() string { return filepath.Join(s.Root, "images") }
func (s *Store) cacheDir() string  { return filepath.Join(s.Root, "cache") }

// Pull downloads the image described by src, verifies it against the published
// checksum and stores it. It is a no-op when the current upstream image is
// already in the store.
//
// An interrupted download is kept as cache/<name>-<tag>.part and resumed with an HTTP
// range request, by this call (after a transient error) or by a later one. Because the
// file name carries the expected checksum, a part of an older upstream image is never reused.
func (s *Store) Pull(ctx context.Context, src config.ImageSource, opt PullOptions) (*Meta, error) {
	opt = opt.withDefaults()
	u, err := url.Parse(src.URL)
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", src.Name, err)
	}
	file := path.Base(u.Path)

	var sum string
	err = retry(ctx, opt, func() (err error) {
		sum, err = fetchChecksum(ctx, opt.HTTP, src, file)
		return err
	})
	if err != nil {
		return nil, err
	}
	tag := sum[:12]
	dir := filepath.Join(s.imagesDir(), src.Name, tag)
	if m, err := readMeta(dir); err == nil && m.Checksum == sum {
		if m.Boot == nil && m.BootNote == "" && opt.QemuImg != "" { // imported before kernels were extracted
			s.addBoot(ctx, opt, m, dir)
			if ctx.Err() == nil {
				if err := writeMeta(dir, m); err != nil {
					return nil, err
				}
			}
		}
		return m, nil
	}

	if err := os.MkdirAll(s.cacheDir(), 0o755); err != nil {
		return nil, err
	}
	s.removeStaleParts()
	partPath := filepath.Join(s.cacheDir(), src.Name+"-"+tag+".part")
	part, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	defer part.Close()
	if err := syscall.Flock(int(part.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another pull of %s is already in progress", src.Name)
		}
		return nil, err
	}

	var size int64
	err = retry(ctx, opt, func() (err error) {
		size, err = downloadInto(ctx, opt, src, part, sum)
		return err
	})
	if err != nil {
		// Keep a partial download for the next attempt, but not an empty or corrupt one.
		if fi, serr := part.Stat(); serr != nil || fi.Size() == 0 || errors.As(err, new(*integrityError)) {
			os.Remove(partPath)
		}
		return nil, err
	}
	if err := part.Sync(); err != nil {
		return nil, err
	}
	if err := vetImage(ctx, opt.QemuImg, partPath); err != nil {
		os.Remove(partPath) // not worth resuming: the file is what the server published
		return nil, fmt.Errorf("%s: %w", src.Name, err)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(partPath, filepath.Join(dir, diskFile)); err != nil {
		return nil, err
	}
	// Golden images are never modified; linked clones depend on that.
	if err := os.Chmod(filepath.Join(dir, diskFile), 0o444); err != nil {
		return nil, err
	}
	m := &Meta{
		Name: src.Name, Tag: tag, SourceURL: src.URL, ChecksumType: src.ChecksumType,
		Checksum: sum, Size: size, FetchedAt: time.Now().UTC().Truncate(time.Second),
	}
	if opt.QemuImg != "" {
		s.addBoot(ctx, opt, m, dir)
	}
	if err := writeMeta(dir, m); err != nil {
		return nil, err
	}
	return m, nil
}

// addBoot takes the kernel and initrd out of the stored image into dir and records them in m. A
// failure is not one for the pull: the image still works as a VM, and the reason is kept in m.
func (s *Store) addBoot(ctx context.Context, opt PullOptions, m *Meta, dir string) {
	if opt.Logf != nil {
		opt.Logf("%s: extracting the kernel and initrd", m.Name)
	}
	b, err := extractBoot(ctx, opt.QemuImg, filepath.Join(dir, diskFile), dir, s.cacheDir())
	if err != nil {
		if ctx.Err() != nil {
			return // interrupted, not impossible: the next pull tries again
		}
		m.BootNote = err.Error()
		if opt.Logf != nil {
			opt.Logf("%s: no kernel for microVMs: %v", m.Name, err)
		}
		return
	}
	m.Boot = b
}

// ExtractBoot (re)takes the kernel and initrd out of the newest stored image called name, for
// images imported before that was done at import, or whose extraction was interrupted. The result is
// in the returned meta: Boot, or BootNote saying why there is none.
func (s *Store) ExtractBoot(ctx context.Context, name, qemuImg string, logf func(string, ...any)) (*Meta, error) {
	_, meta, err := s.Disk(name)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(s.imagesDir(), name, meta.Tag)
	m := *meta
	m.Boot, m.BootNote = nil, ""
	s.addBoot(ctx, PullOptions{QemuImg: qemuImg, Logf: logf}, &m, dir)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := writeMeta(dir, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func writeMeta(dir string, m *Meta) error {
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, metaFile), data, 0o644)
}

// removeStaleParts deletes abandoned partial downloads so they do not fill the disk.
func (s *Store) removeStaleParts() {
	parts, _ := filepath.Glob(filepath.Join(s.cacheDir(), "*.part"))
	for _, p := range parts {
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > partMaxAge {
			os.Remove(p)
		}
	}
}

// List returns every image in the store, newest first within each name.
func (s *Store) List() ([]Meta, error) {
	names, err := os.ReadDir(s.imagesDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Meta
	for _, n := range names {
		tags, err := os.ReadDir(filepath.Join(s.imagesDir(), n.Name()))
		if err != nil {
			return nil, err
		}
		for _, t := range tags {
			m, err := readMeta(filepath.Join(s.imagesDir(), n.Name(), t.Name()))
			if err != nil {
				continue // a half-written or foreign directory is not an image
			}
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].FetchedAt.After(out[j].FetchedAt)
	})
	return out, nil
}

// Disk returns the path of the newest stored image with the given name.
func (s *Store) Disk(name string) (string, *Meta, error) {
	all, err := s.List()
	if err != nil {
		return "", nil, err
	}
	for i := range all {
		if all[i].Name == name {
			return filepath.Join(s.imagesDir(), name, all[i].Tag, diskFile), &all[i], nil
		}
	}
	return "", nil, fmt.Errorf("%w: %q (try: bn image pull %s)", ErrNotFound, name, name)
}

func readMeta(dir string) (*Meta, error) {
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, diskFile)); err != nil {
		return nil, err
	}
	return &m, nil
}

// vetImage refuses a downloaded image that is not a self-contained qcow2 file. The checksum only says the file is the
// one the server published; if the server is compromised that is the attacker's file, and a qcow2 header can name any
// file of this host as its backing file or external data file, which the root-run qemu-img and QEMU would then open
// (a copy of the image, made for each instance, carries the header along). Without a qemu-img binary the image cannot
// be inspected here, and the same binary is needed to use it, so the check is skipped only in that case (tests).
func vetImage(ctx context.Context, qemuImg, path string) error {
	if qemuImg == "" {
		return nil
	}
	info, err := disk.QemuImg{Bin: qemuImg}.InfoAs(ctx, path, "qcow2")
	if err != nil {
		return fmt.Errorf("the download is not a readable qcow2 image: %w", err)
	}
	if ext := info.External(); ext != "" {
		return fmt.Errorf("the download is a qcow2 image with a %s, which baryon will not open", ext)
	}
	return nil
}
