package image

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Ref names one version of an image.
type Ref struct{ Name, Tag string }

func (r Ref) String() string { return r.Name + "@" + r.Tag }

// ParseRef reads NAME or NAME@TAG; Tag is empty for the first form.
func ParseRef(s string) (Ref, error) {
	name, tag, _ := strings.Cut(s, "@")
	if name == "" || strings.ContainsAny(name+tag, "/\\\x00") || name == "." || name == ".." || tag == "." || tag == ".." {
		return Ref{}, fmt.Errorf("%q is not an image reference (use NAME or NAME@TAG)", s)
	}
	return Ref{name, tag}, nil
}

// InUse says whether something depends on a version of an image: a linked clone's disk is an overlay on it.
type InUse func(Ref) bool

// Remove deletes versions of an image. With an empty Tag that is every version of the name; a version that
// is in use is never removed. It returns what it removed and what it kept because it is in use. An error
// is returned when nothing matched, or when a version that was asked for by tag is in use.
func (s *Store) Remove(ref Ref, inUse InUse) (removed, kept []Ref, err error) {
	all, err := s.List()
	if err != nil {
		return nil, nil, err
	}
	var matched, prefixed []Ref
	for _, m := range all {
		switch {
		case m.Name != ref.Name:
		case ref.Tag == "" || m.Tag == ref.Tag:
			matched = append(matched, Ref{m.Name, m.Tag})
		case strings.HasPrefix(m.Tag, ref.Tag):
			prefixed = append(prefixed, Ref{m.Name, m.Tag})
		}
	}
	if len(matched) == 0 && len(prefixed) > 1 {
		return nil, nil, fmt.Errorf("%s matches %d versions (%v): give more of the tag", ref, len(prefixed), prefixed)
	}
	if len(matched) == 0 {
		matched = prefixed
	}
	if len(matched) == 0 {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	for _, r := range matched {
		if inUse != nil && inUse(r) {
			kept = append(kept, r)
			continue
		}
		if err := s.removeVersion(r); err != nil {
			return removed, kept, err
		}
		removed = append(removed, r)
	}
	if ref.Tag != "" && len(kept) > 0 {
		return removed, kept, fmt.Errorf("%s is the base of a linked clone and stays: delete that instance first", kept[0])
	}
	return removed, kept, nil
}

func (s *Store) removeVersion(r Ref) error {
	dir := filepath.Join(s.imagesDir(), r.Name, r.Tag)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	// The last version takes its name's directory with it.
	if rest, err := os.ReadDir(filepath.Join(s.imagesDir(), r.Name)); err == nil && len(rest) == 0 {
		os.Remove(filepath.Join(s.imagesDir(), r.Name))
	}
	return nil
}

// PruneResult says what Prune did, or in a dry run would do.
type PruneResult struct {
	Removed  []Ref
	Kept     []Ref    // old versions kept because they are in use
	Partials []string // abandoned partial downloads
	Freed    int64    // bytes
}

// Prune removes all but the newest keep versions of every image (at least one is always kept), except the
// ones in use, and the partial downloads nobody is writing to. With dryRun it only reports.
func (s *Store) Prune(keep int, inUse InUse, dryRun bool) (*PruneResult, error) {
	if keep < 1 {
		return nil, errors.New("keep at least one version of each image")
	}
	all, err := s.List() // newest first within each name
	if err != nil {
		return nil, err
	}
	res := &PruneResult{}
	seen := map[string]int{}
	for _, m := range all {
		seen[m.Name]++
		if seen[m.Name] <= keep {
			continue
		}
		r := Ref{m.Name, m.Tag}
		if inUse != nil && inUse(r) {
			res.Kept = append(res.Kept, r)
			continue
		}
		res.Freed += m.Size
		res.Removed = append(res.Removed, r)
		if !dryRun {
			if err := s.removeVersion(r); err != nil {
				return res, err
			}
		}
	}
	parts, _ := filepath.Glob(filepath.Join(s.cacheDir(), "*.part"))
	sort.Strings(parts)
	for _, p := range parts {
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		// A download in progress holds the lock (see Pull); only a part nobody holds is abandoned.
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			continue
		}
		if st, err := f.Stat(); err == nil {
			res.Freed += st.Size()
		}
		res.Partials = append(res.Partials, p)
		if !dryRun {
			os.Remove(p)
		}
		f.Close()
	}
	return res, nil
}
