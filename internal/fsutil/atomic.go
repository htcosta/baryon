// Package fsutil holds small filesystem helpers shared across baryon.
package fsutil

import (
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
)

// WriteFileAtomic writes data via a temp file in the same directory, syncs it and renames
// it into place, so readers see either the old or the new content, never a partial file.
func WriteFileAtomic(name string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(name), filepath.Base(name)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), name)
}

// CopyFileAtomic copies src to dst the same way WriteFileAtomic writes: dst is never seen half written.
func CopyFileAtomic(dst, src string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return WriteFileFrom(dst, in, perm)
}

// WriteFileFrom writes everything r yields to dst, atomically like WriteFileAtomic.
func WriteFileFrom(dst string, r io.Reader, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// SameContent reports whether two files exist and hold the same bytes.
func SameContent(a, b string) bool {
	sum := func(p string) ([sha256.Size]byte, bool) {
		var out [sha256.Size]byte
		f, err := os.Open(p)
		if err != nil {
			return out, false
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return out, false
		}
		copy(out[:], h.Sum(nil))
		return out, true
	}
	sa, ok := sum(a)
	if !ok {
		return false
	}
	sb, ok := sum(b)
	return ok && sa == sb
}
