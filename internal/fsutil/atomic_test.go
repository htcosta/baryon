package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.yaml")
	for _, content := range []string{"first", "second, longer than the first"} {
		if err := WriteFileAtomic(f, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(f); string(got) != content {
			t.Errorf("content = %q, want %q", got, content)
		}
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("temp files left behind: %v", ents)
	}
	if err := WriteFileAtomic(filepath.Join(dir, "missing", "x"), nil, 0o600); err == nil {
		t.Error("writing into a missing directory must fail")
	}
}

func TestCopyFileAtomic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CopyFileAtomic(dst, src, 0o755); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "payload" {
		t.Fatalf("dst = %q", b)
	}
	if st, _ := os.Stat(dst); st.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", st.Mode())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("temporary files left behind: %v", entries)
	}
	// A failed copy leaves the existing file alone.
	if err := CopyFileAtomic(dst, filepath.Join(dir, "missing"), 0o755); err == nil {
		t.Fatal("copying a missing file succeeded")
	}
	if b, _ := os.ReadFile(dst); string(b) != "payload" {
		t.Errorf("dst changed by a failed copy: %q", b)
	}
}

func TestSameContent(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o644)
		return p
	}
	a, b, c := write("a", "one"), write("b", "one"), write("c", "two")
	if !SameContent(a, b) || SameContent(a, c) {
		t.Error("content comparison is wrong")
	}
	if SameContent(a, filepath.Join(dir, "missing")) || SameContent(filepath.Join(dir, "missing"), a) {
		t.Error("a missing file is not the same as anything")
	}
}
