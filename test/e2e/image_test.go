//go:build e2e

package e2e

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/image"
)

func images(t testing.TB) []image.Meta {
	t.Helper()
	var all []image.Meta
	out := bn(t, "image", "list", "--output", "json")
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		t.Fatalf("image list: %v\n%s", err, out)
	}
	return all
}

func versions(t testing.TB, name string) []image.Meta {
	t.Helper()
	var out []image.Meta
	for _, m := range images(t) {
		if m.Name == name {
			out = append(out, m)
		}
	}
	return out
}

// ensureImage pulls an image a group needs, so that the group can run on its own.
func ensureImage(t testing.TB, name string) image.Meta {
	t.Helper()
	if len(versions(t, name)) == 0 {
		bn(t, "image", "pull", name)
	}
	all := versions(t, name)
	if len(all) == 0 {
		t.Fatalf("image %s was pulled and is not listed", name)
	}
	return all[len(all)-1]
}

// serveImages serves dir over HTTPS on the address the local image sources of the configuration name.
func serveImages(t *testing.T, dir string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:8443")
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: http.FileServer(http.Dir(dir)), ReadHeaderTimeout: 10 * time.Second}
	go s.ServeTLS(l, filepath.Join(dataDir, "pki/cert.pem"), filepath.Join(dataDir, "pki/key.pem"))
	t.Cleanup(func() { s.Close() })
}

// publish writes a new version of the local images, with the checksum files of their publisher.
func publish(t *testing.T, dir, size string) {
	t.Helper()
	var sums256, sums512 strings.Builder
	for _, name := range []string{"local256.qcow2", "local512.qcow2", "localbad.qcow2"} {
		path := filepath.Join(dir, name)
		sh(t, "qemu-img", "create", "-q", "-f", "qcow2", path, size)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		h256, h512 := sha256.Sum256(data), sha512.Sum512(data)
		if name == "localbad.qcow2" {
			h256 = sha256.Sum256([]byte("something else"))
		}
		sums256.WriteString(hex.EncodeToString(h256[:]) + "  " + name + "\n")
		sums512.WriteString(hex.EncodeToString(h512[:]) + "  " + name + "\n")
	}
	write(t, filepath.Join(dir, "SHA256SUMS"), sums256.String())
	write(t, filepath.Join(dir, "SHA512SUMS"), sums512.String())
}

func testImages(t *testing.T) {
	for _, name := range []string{"debian-13", "almalinux-9"} {
		m := ensureImage(t, name)
		if m.Boot == nil || m.Boot.Kernel == "" || m.Boot.Initrd == "" {
			t.Errorf("%s: no kernel and initrd were taken out: %s", name, m.BootNote)
		}
	}

	dir := scratch(t)
	publish(t, dir, "64M")
	serveImages(t, dir)

	bn(t, "image", "pull", "local256", "local512")
	bnFail(t, "checksum", "image", "pull", "localbad")
	if got := versions(t, "localbad"); len(got) != 0 {
		t.Errorf("an image with a wrong checksum was stored: %+v", got)
	}
	contains(t, "image list", bn(t, "image", "list"), "debian-13", "almalinux-9", "local256", "local512")
	contains(t, "image list -o yaml", bn(t, "image", "list", "-o", "yaml"), "name: local256")

	first := versions(t, "local256")[0].Tag
	time.Sleep(time.Second) // versions are ordered by when they were fetched
	publish(t, dir, "128M")
	bn(t, "image", "pull", "local256")
	if got := versions(t, "local256"); len(got) != 2 {
		t.Fatalf("after a new release there are %d versions of local256", len(got))
	}
	contains(t, "prune --dry-run", bn(t, "image", "prune", "--dry-run"), "local256")
	if got := versions(t, "local256"); len(got) != 2 {
		t.Fatalf("prune --dry-run removed something: %+v", got)
	}
	bn(t, "image", "prune", "--keep", "1")
	if got := versions(t, "local256"); len(got) != 1 || got[0].Tag == first {
		t.Fatalf("prune --keep 1 left %+v (the first release was %s)", got, first)
	}

	bn(t, "image", "rm", "local256@"+versions(t, "local256")[0].Tag, "local512")
	if len(versions(t, "local256"))+len(versions(t, "local512")) != 0 {
		t.Errorf("images are still there after rm: %+v", images(t))
	}
	bnFail(t, "", "image", "rm", "nosuchimage")

	// --all takes every source: the good ones are stored although one is bad.
	bnFail(t, "localbad", "image", "pull", "--all")
	if len(versions(t, "local256")) != 1 || len(versions(t, "local512")) != 1 {
		t.Errorf("pull --all did not store the good images: %+v", images(t))
	}
	bn(t, "image", "rm", "local256", "local512")
	bnFail(t, "--all", "image", "pull")
}
