package image

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// seed stores image versions, oldest first, each with a disk of the given size.
func seed(t *testing.T, s *Store, name string, size int64, tags ...string) {
	t.Helper()
	for i, tag := range tags {
		dir := filepath.Join(s.imagesDir(), name, tag)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, diskFile), make([]byte, 16), 0o444); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC)
		if err := writeMeta(dir, &Meta{Name: name, Tag: tag, Size: size, FetchedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
}

func tags(t *testing.T, s *Store) []string {
	t.Helper()
	all, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range all {
		out = append(out, m.Name+"@"+m.Tag)
	}
	return out
}

func TestParseRef(t *testing.T) {
	if r, err := ParseRef("debian-13@abc123"); err != nil || r != (Ref{"debian-13", "abc123"}) {
		t.Errorf("%+v, %v", r, err)
	}
	if r, err := ParseRef("debian-13"); err != nil || r.Tag != "" {
		t.Errorf("%+v, %v", r, err)
	}
	for _, bad := range []string{"", "@x", "../x", "a/b", "a@../b", ".."} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("%q accepted: it would reach outside the store", bad)
		}
	}
}

func TestRemoveOneVersionByTagOrPrefix(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	seed(t, s, "deb", 100, "aaa111", "aab222", "bbb333")
	removed, _, err := s.Remove(Ref{"deb", "bbb"}, nil)
	if err != nil || len(removed) != 1 || removed[0].Tag != "bbb333" {
		t.Fatalf("removed %v, %v", removed, err)
	}
	if _, _, err := s.Remove(Ref{"deb", "aa"}, nil); err == nil || !strings.Contains(err.Error(), "matches 2 versions") {
		t.Fatalf("an ambiguous prefix must not delete anything: %v", err)
	}
	if got := tags(t, s); len(got) != 2 {
		t.Fatalf("left %v", got)
	}
	if _, _, err := s.Remove(Ref{"deb", "zzz"}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown tag: %v", err)
	}
}

func TestRemovingAllVersionsTakesTheNameWithIt(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	seed(t, s, "deb", 100, "aaa111", "bbb222")
	seed(t, s, "alma", 100, "ccc333")
	removed, _, err := s.Remove(Ref{Name: "deb"}, nil)
	if err != nil || len(removed) != 2 {
		t.Fatalf("removed %v, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(s.imagesDir(), "deb")); err == nil {
		t.Error("the empty name directory was left")
	}
	if got := tags(t, s); len(got) != 1 || got[0] != "alma@ccc333" {
		t.Errorf("other images were touched: %v", got)
	}
}

func TestAVersionInUseIsNeverRemoved(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	seed(t, s, "deb", 100, "aaa111", "bbb222")
	inUse := func(r Ref) bool { return r.Tag == "aaa111" }
	removed, kept, err := s.Remove(Ref{Name: "deb"}, inUse)
	if err != nil || len(removed) != 1 || len(kept) != 1 || kept[0].Tag != "aaa111" {
		t.Fatalf("by name: removed %v kept %v, %v", removed, kept, err)
	}
	if _, _, err := s.Remove(Ref{"deb", "aaa111"}, inUse); err == nil || !strings.Contains(err.Error(), "linked clone") {
		t.Fatalf("asking for the one in use by name must fail: %v", err)
	}
	if got := tags(t, s); len(got) != 1 || got[0] != "deb@aaa111" {
		t.Errorf("left %v", got)
	}
}

func TestPruneKeepsTheNewestAndWhatIsInUse(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	seed(t, s, "deb", 100, "v1", "v2", "v3", "v4") // v4 is the newest
	seed(t, s, "alma", 50, "w1")
	inUse := func(r Ref) bool { return r.Tag == "v1" }

	dry, err := s.Prune(1, inUse, true)
	if err != nil || len(dry.Removed) != 2 || len(dry.Kept) != 1 || dry.Freed != 200 {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	if len(tags(t, s)) != 5 {
		t.Fatal("a dry run removed something")
	}
	res, err := s.Prune(1, inUse, false)
	if err != nil || len(res.Removed) != 2 {
		t.Fatalf("%+v, %v", res, err)
	}
	got := strings.Join(tags(t, s), " ")
	if got != "alma@w1 deb@v4 deb@v1" && got != "alma@w1 deb@v1 deb@v4" {
		t.Errorf("left %q: the newest of each and the one in use", got)
	}
	if _, err := s.Prune(0, nil, false); err == nil {
		t.Error("keep 0 would delete every image")
	}
}

func TestPruneRemovesAbandonedDownloadsButNotOnesInProgress(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	os.MkdirAll(s.cacheDir(), 0o755)
	abandoned := filepath.Join(s.cacheDir(), "deb-aaa.part")
	active := filepath.Join(s.cacheDir(), "deb-bbb.part")
	os.WriteFile(abandoned, make([]byte, 1000), 0o644)
	os.WriteFile(active, make([]byte, 500), 0o644)
	f, err := os.OpenFile(active, os.O_RDWR, 0) // what Pull holds while it downloads
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	res, err := s.Prune(1, nil, false)
	if err != nil || len(res.Partials) != 1 || res.Freed != 1000 {
		t.Fatalf("%+v, %v", res, err)
	}
	if _, err := os.Stat(abandoned); err == nil {
		t.Error("the abandoned part is still there")
	}
	if _, err := os.Stat(active); err != nil {
		t.Error("a download in progress was deleted")
	}
}
