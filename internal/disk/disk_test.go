package disk

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const mib = 1 << 20

// qemuImg returns a QemuImg, skipping the test when qemu-img is not installed.
// Set QEMU_IMG to use a binary that is not on PATH.
func qemuImg(t *testing.T) QemuImg {
	t.Helper()
	bin := os.Getenv("QEMU_IMG")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("qemu-img"); err != nil {
			t.Skip("qemu-img not installed (set QEMU_IMG to run the disk tests)")
		}
	}
	return QemuImg{Bin: bin}
}

// goldenImage makes a small qcow2 whose first megabyte is a known pattern.
func goldenImage(t *testing.T, q QemuImg, size int64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "golden.qcow2")
	if err := q.Create(context.Background(), p, size); err != nil {
		t.Fatal(err)
	}
	// Write a pattern through qemu-io so the image has real content to compare.
	bin := filepath.Join(filepath.Dir(q.Bin), "qemu-io")
	if q.Bin == "" || q.Bin == "qemu-img" {
		bin = "qemu-io"
	}
	if out, err := exec.Command(bin, "-c", "write -P 0xab 0 1M", p).CombinedOutput(); err != nil {
		t.Skipf("qemu-io unavailable: %v: %s", err, out)
	}
	if err := os.Chmod(p, 0o444); err != nil {
		t.Fatal(err)
	}
	return p
}

// content returns the raw bytes of a disk as the guest would see them.
func content(t *testing.T, q QemuImg, p string) []byte {
	t.Helper()
	raw := filepath.Join(t.TempDir(), "raw")
	if _, err := q.run(context.Background(), "convert", "-O", "raw", p, raw); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCreateAndInfo(t *testing.T) {
	q := qemuImg(t)
	p := filepath.Join(t.TempDir(), "blank.qcow2")
	if err := q.Create(context.Background(), p, 8*mib); err != nil {
		t.Fatal(err)
	}
	info, err := q.Info(context.Background(), p)
	if err != nil || info.Format != "qcow2" || info.VirtualSize != 8*mib || info.BackingFile != "" {
		t.Fatalf("info = %+v, %v", info, err)
	}
	if err := q.Create(context.Background(), p, 0); err == nil {
		t.Error("a zero size must be rejected")
	}
}

func TestCloneFullIsIndependent(t *testing.T) {
	q := qemuImg(t)
	ctx := context.Background()
	golden := goldenImage(t, q, 8*mib)
	dst := filepath.Join(t.TempDir(), "vm.qcow2")
	if err := q.CloneFull(ctx, golden, dst, 0); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(dst)
	if fi.Mode().Perm()&0o200 == 0 {
		t.Errorf("the copy must be writable even though the golden image is read-only: %v", fi.Mode())
	}
	info, _ := q.Info(ctx, dst)
	if info.BackingFile != "" || info.VirtualSize != 8*mib {
		t.Errorf("info = %+v: a full copy has no backing file", info)
	}
	if !bytes.Equal(content(t, q, dst), content(t, q, golden)) {
		t.Error("copy differs from the golden image")
	}
	if err := q.CloneFull(ctx, golden, dst, 0); err == nil {
		t.Error("CloneFull must not overwrite an existing disk")
	}
}

func TestCloneFullGrows(t *testing.T) {
	q := qemuImg(t)
	ctx := context.Background()
	golden := goldenImage(t, q, 8*mib)
	dst := filepath.Join(t.TempDir(), "vm.qcow2")
	if err := q.CloneFull(ctx, golden, dst, 32*mib); err != nil {
		t.Fatal(err)
	}
	if info, _ := q.Info(ctx, dst); info.VirtualSize != 32*mib {
		t.Errorf("virtual size = %d, want %d", info.VirtualSize, 32*mib)
	}
	small := filepath.Join(t.TempDir(), "small.qcow2")
	err := q.CloneFull(ctx, golden, small, 4*mib)
	if err == nil || !strings.Contains(err.Error(), "smaller") {
		t.Errorf("shrinking: err = %v", err)
	}
	if _, err := os.Stat(small); !os.IsNotExist(err) {
		t.Error("a failed clone must not leave a file behind")
	}
}

func TestCloneLinkedAndFlatten(t *testing.T) {
	q := qemuImg(t)
	ctx := context.Background()
	golden := goldenImage(t, q, 8*mib)
	dst := filepath.Join(t.TempDir(), "vm.qcow2")
	if err := q.CloneLinked(ctx, golden, dst, 0); err != nil {
		t.Fatal(err)
	}
	info, err := q.Info(ctx, dst)
	if err != nil || info.BackingFile != golden || info.VirtualSize != 8*mib {
		t.Fatalf("info = %+v, %v", info, err)
	}
	if fi, _ := os.Stat(dst); fi.Size() > 1*mib {
		t.Errorf("a linked clone should be tiny, is %d bytes", fi.Size())
	}
	if !bytes.Equal(content(t, q, dst), content(t, q, golden)) {
		t.Error("the overlay must read through to the golden image")
	}

	// After flattening, the clone survives the golden image disappearing.
	before := content(t, q, dst)
	if err := q.Flatten(ctx, dst); err != nil {
		t.Fatal(err)
	}
	os.Chmod(golden, 0o644)
	os.Remove(golden)
	info, err = q.Info(ctx, dst)
	if err != nil || info.BackingFile != "" {
		t.Fatalf("after flatten: %+v, %v", info, err)
	}
	if !bytes.Equal(content(t, q, dst), before) {
		t.Error("flattening changed the data")
	}
}

func TestCloneLinkedGrowsAndNeedsAbsolutePath(t *testing.T) {
	q := qemuImg(t)
	ctx := context.Background()
	golden := goldenImage(t, q, 8*mib)
	dst := filepath.Join(t.TempDir(), "vm.qcow2")
	if err := q.CloneLinked(ctx, golden, dst, 16*mib); err != nil {
		t.Fatal(err)
	}
	if info, _ := q.Info(ctx, dst); info.VirtualSize != 16*mib {
		t.Errorf("virtual size = %d", info.VirtualSize)
	}
	if err := q.CloneLinked(ctx, "relative/golden.qcow2", filepath.Join(t.TempDir(), "x"), 0); err == nil {
		t.Error("a relative backing path must be rejected: it would break when the cwd changes")
	}
}

func TestInfoWithMissingBackingFile(t *testing.T) {
	q := qemuImg(t)
	ctx := context.Background()
	golden := goldenImage(t, q, 8*mib)
	dst := filepath.Join(t.TempDir(), "vm.qcow2")
	if err := q.CloneLinked(ctx, golden, dst, 0); err != nil {
		t.Fatal(err)
	}
	os.Chmod(golden, 0o644)
	os.Remove(golden)
	info, err := q.Info(ctx, dst)
	if err != nil || info.BackingFile != golden {
		t.Fatalf("Info must work without the backing file: %+v, %v", info, err)
	}
}

func TestErrorsCarryQemuImgOutput(t *testing.T) {
	q := qemuImg(t)
	_, err := q.Info(context.Background(), filepath.Join(t.TempDir(), "missing.qcow2"))
	if err == nil || !strings.Contains(err.Error(), "qemu-img info") {
		t.Errorf("err = %v", err)
	}
}

func TestCopyDataCopiesAndStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	data := bytes.Repeat([]byte("golden"), 100000)
	src := filepath.Join(dir, "src")
	os.WriteFile(src, data, 0o644)

	open := func(name string) (*os.File, *os.File) {
		in, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { in.Close(); out.Close() })
		return in, out
	}

	in, out := open("copy")
	if err := copyData(context.Background(), out, in); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out.Name()); !bytes.Equal(got, data) {
		t.Error("fallback copy differs from the source")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	in, out = open("canceled")
	if err := copyData(ctx, out, in); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// fakeQemuImg writes a qemu-img that records its arguments in a log file and prints canned JSON, so the parts that read
// a file's description can be tested without the real program.
func fakeQemuImg(t *testing.T, json string) (QemuImg, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "args.log")
	bin := filepath.Join(dir, "qemu-img")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\ncat <<'EOF'\n" + json + "\nEOF\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return QemuImg{Bin: bin}, log
}

func TestInfoExternalNamesWhatAnImageWouldOpen(t *testing.T) {
	cases := []struct{ name, json, want string }{
		{"self-contained", `{"format":"qcow2","virtual-size":1,"format-specific":{"type":"qcow2","data":{"compat":"1.1"}}}`, ""},
		{"backing file", `{"format":"qcow2","full-backing-filename":"/etc/shadow","backing-filename":"/etc/shadow"}`, "backing file /etc/shadow"},
		{"backing file that cannot be resolved", `{"format":"qcow2","backing-filename":"../other/disk.qcow2"}`, "backing file ../other/disk.qcow2"},
		{"external data file", `{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/var/lib/baryon/secret"}}}`, "data file /var/lib/baryon/secret"},
		{"no format details", `{"format":"raw","virtual-size":512}`, ""},
		{"details that are not an object", `{"format":"luks","format-specific":{"type":"luks","data":[1,2]}}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, _ := fakeQemuImg(t, c.json)
			info, err := q.Info(context.Background(), "/x")
			if err != nil {
				t.Fatal(err)
			}
			if got := info.External(); got != c.want {
				t.Errorf("External() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestInfoAsTellsQemuImgTheFormat(t *testing.T) {
	q, log := fakeQemuImg(t, `{"format":"qcow2"}`)
	if _, err := q.InfoAs(context.Background(), "/disk", "qcow2"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Info(context.Background(), "/disk"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "-f qcow2") || strings.Contains(lines[1], "-f ") {
		t.Errorf("arguments were %q: InfoAs must pass -f qcow2, Info must not pass -f", lines)
	}
}

func TestLooksLikeQcow2(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, c := range map[string]struct {
		data []byte
		want bool
	}{
		"qcow2": {append([]byte("QFI\xfb"), make([]byte, 100)...), true},
		"raw":   {make([]byte, 100), false},
		"short": {[]byte("QF"), false},
		"empty": {nil, false},
	} {
		got, err := LooksLikeQcow2(write(name, c.data))
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, c.want)
		}
	}
	if _, err := LooksLikeQcow2(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file must be an error")
	}
}
