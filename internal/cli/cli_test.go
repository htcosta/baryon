package cli

import (
	"bytes"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/config"
)

type result struct {
	out, errOut string
	err         error
}

func run(t *testing.T, o Options, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	o.Stdout, o.Stderr = &out, &errOut
	root := NewRoot(o)
	root.SetArgs(args)
	err := root.Execute()
	return result{out.String(), errOut.String(), err}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestVersion(t *testing.T) {
	r := run(t, Options{Version: "1.2.3"}, "version")
	if r.err != nil || r.out != "1.2.3\n" {
		t.Errorf("out=%q err=%v", r.out, r.err)
	}
}

func TestVersionLongListsOnlyWhatIsKnown(t *testing.T) {
	full := Options{Version: "1.2.3", Build: BuildInfo{Commit: "0123456789abcdef0123", Time: "2026-12-24T10:00:00Z", Modified: true, Go: "go1.27.5", Platform: "linux/amd64"}}
	r := run(t, full, "version", "--long")
	want := "baryon 1.2.3\ncommit   0123456789ab (modified)\nbuilt    2026-12-24T10:00:00Z\ngo       go1.27.5 linux/amd64\n"
	if r.err != nil || r.out != want {
		t.Errorf("out=%q err=%v", r.out, r.err)
	}
	r = run(t, Options{Version: "dev"}, "version", "--long")
	if r.err != nil || r.out != "baryon dev\n" {
		t.Errorf("an empty build info should print the version only: out=%q err=%v", r.out, r.err)
	}
	r = run(t, full, "version")
	if r.out != "1.2.3\n" {
		t.Errorf("plain version must stay one line: %q", r.out)
	}
}

func TestConfigShowDefaultsIsTheShippedFile(t *testing.T) {
	r := run(t, Options{}, "config", "show", "--defaults")
	if r.err != nil || r.out != string(config.DefaultYAML()) {
		t.Fatalf("err=%v out differs from the embedded default", r.err)
	}
}

func TestConfigShowEffectiveRoundTrips(t *testing.T) {
	f := writeConfig(t, "storage:\n  path: /data/baryon\n")
	r := run(t, Options{}, "--config", f, "config", "show")
	if r.err != nil {
		t.Fatal(r.err)
	}
	var got config.Config
	if err := yaml.Unmarshal([]byte(r.out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Storage.Path != "/data/baryon" || got.Daemon.Group != "baryon" || len(got.Images.Sources) != 4 {
		t.Errorf("effective config = %+v", got)
	}
}

func TestConfigValidate(t *testing.T) {
	if r := run(t, Options{}, "--config", writeConfig(t, ""), "config", "validate"); r.err != nil || !strings.Contains(r.out, "valid") {
		t.Errorf("valid config: out=%q err=%v", r.out, r.err)
	}
	r := run(t, Options{}, "--config", writeConfig(t, "storage:\n  path: rel\nimages:\n  sources:\n    - {name: A, url: http://x, checksum_url: http://x, checksum_type: md5}\n"), "config", "validate")
	if r.err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"storage.path", "name must match", "https URL", "checksum_type"} {
		if !strings.Contains(r.err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, r.err)
		}
	}
	if r := run(t, Options{}, "--config", "/nonexistent/config.yaml", "config", "validate"); r.err == nil {
		t.Error("a missing explicit --config must be an error")
	}
}

func TestStorageFlagOverridesConfig(t *testing.T) {
	r := run(t, Options{}, "--config", writeConfig(t, "storage:\n  path: /from/config\n"), "--storage", "/from/flag", "config", "show")
	if r.err != nil || !strings.Contains(r.out, "path: /from/flag") {
		t.Errorf("out=%q err=%v", r.out, r.err)
	}
	if r := run(t, Options{}, "--storage", "relative", "config", "validate"); r.err == nil {
		t.Error("a relative --storage must be rejected")
	}
}

func TestImageListEmptyFormats(t *testing.T) {
	dir := t.TempDir()
	r := run(t, Options{}, "--storage", dir, "image", "list")
	if r.err != nil || !strings.HasPrefix(r.out, "NAME") || strings.Count(r.out, "\n") != 1 {
		t.Errorf("table: out=%q err=%v", r.out, r.err)
	}
	r = run(t, Options{}, "--storage", dir, "image", "list", "-o", "json")
	if r.err != nil || strings.TrimSpace(r.out) != "[]" {
		t.Errorf("json: out=%q err=%v", r.out, r.err)
	}
	if r := run(t, Options{}, "--storage", dir, "image", "list", "-o", "xml"); r.err == nil {
		t.Error("unknown format must fail")
	}
}

func TestImagePullThenList(t *testing.T) {
	disk := append([]byte{'Q', 'F', 'I', 0xfb}, []byte(strings.Repeat("x", 5000))...)
	mux := http.NewServeMux()
	mux.HandleFunc("/a.qcow2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(disk)))
		w.Write(disk)
	})
	mux.HandleFunc("/SUMS", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%x  a.qcow2\n", sha512.Sum512(disk))
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	// a pulled image is inspected with qemu-img (a backing file is refused): this one says it is self-contained
	img := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(img, []byte("#!/bin/sh\necho '{\"format\":\"qcow2\",\"virtual-size\":1}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := writeConfig(t, fmt.Sprintf("qemu:\n  img: %s\nimages:\n  sources:\n    - {name: tiny, url: %s/a.qcow2, checksum_url: %s/SUMS, checksum_type: sha512}\n", img, srv.URL, srv.URL))
	store := t.TempDir()
	o := Options{HTTP: srv.Client()}

	r := run(t, o, "--config", f, "--storage", store, "image", "pull", "tiny")
	if r.err != nil || !strings.HasPrefix(r.out, "tiny ") || !strings.Contains(r.errOut, "100%") {
		t.Fatalf("pull: out=%q err=%q %v", r.out, r.errOut, r.err)
	}

	r = run(t, o, "--config", f, "--storage", store, "image", "list", "-o", "json")
	var metas []struct{ Name, Tag string }
	if err := json.Unmarshal([]byte(r.out), &metas); err != nil || len(metas) != 1 || metas[0].Name != "tiny" {
		t.Fatalf("list: out=%q err=%v", r.out, err)
	}
}

func TestImagePullArguments(t *testing.T) {
	store := t.TempDir()
	for name, args := range map[string][]string{
		"nothing":         {"image", "pull"},
		"names and --all": {"image", "pull", "debian-13", "--all"},
	} {
		if r := run(t, Options{}, append([]string{"--storage", store}, args...)...); r.err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	r := run(t, Options{}, "--storage", store, "image", "pull", "no-such-image")
	if r.err == nil || !strings.Contains(r.err.Error(), `no image source "no-such-image"`) {
		t.Errorf("err = %v", r.err)
	}
}

func TestHumanSize(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 343736320: "327.8 MiB", 3 << 30: "3.0 GiB"} {
		if got := humanSize(in); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestImageRemoveAndPruneThroughTheCLI(t *testing.T) {
	store := t.TempDir()
	for i, tag := range []string{"aaa111aaa111", "bbb222bbb222"} {
		dir := filepath.Join(store, "images", "deb", tag)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "disk.qcow2"), []byte("x"), 0o444)
		os.WriteFile(filepath.Join(dir, "image.yaml"), []byte(fmt.Sprintf("name: deb\ntag: %s\nsize: 10\nfetched_at: 2026-01-0%dT00:00:00Z\n", tag, i+1)), 0o644)
	}
	// A linked clone based on the older version.
	idir := filepath.Join(store, "instances", "web1")
	os.MkdirAll(idir, 0o755)
	os.WriteFile(filepath.Join(idir, "instance.yaml"), []byte("name: web1\nkind: vm\nimage: deb\nimage_tag: aaa111aaa111\nclone: linked\nmac: 52:54:00:00:00:01\ncreated_at: 2026-01-01T00:00:00Z\n"), 0o644)

	r := run(t, Options{}, "--storage", store, "image", "prune", "--dry-run")
	if r.err != nil || !strings.Contains(r.out, "kept deb@aaa111aaa111") || !strings.Contains(r.out, "would free") {
		t.Fatalf("dry run: %q %v", r.out, r.err)
	}
	r = run(t, Options{}, "--storage", store, "image", "rm", "deb")
	if r.err != nil || !strings.Contains(r.out, "removed deb@bbb222bbb222") || !strings.Contains(r.out, "kept deb@aaa111aaa111") {
		t.Fatalf("rm by name: %q %v", r.out, r.err)
	}
	if r := run(t, Options{}, "--storage", store, "image", "rm", "deb@aaa"); r.err == nil || !strings.Contains(r.err.Error(), "linked clone") {
		t.Errorf("removing the base of a linked clone: %v", r.err)
	}
	if r := run(t, Options{}, "--storage", store, "image", "rm", "nope"); r.err == nil {
		t.Error("an unknown image must fail")
	}
}

// runOpts is run with the error reported the way main does, so a test sees what a person would.
func runOpts(t *testing.T, o Options, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	o.Stdout, o.Stderr = &out, &errOut
	root, a := build(o)
	root.SetArgs(args)
	err := root.Execute()
	if err != nil {
		a.report(err)
	}
	return result{out.String(), errOut.String(), err}
}
