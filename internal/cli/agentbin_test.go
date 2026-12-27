package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/fsutil"
)

func TestPrepareAgentBinaryCopiesTheRunningExecutableOnce(t *testing.T) {
	storage := t.TempDir()
	got, err := prepareAgentBinary(storage)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(storage, "agent", "baryon"); got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	self, _ := os.Executable()
	if !fsutil.SameContent(self, got) {
		t.Fatal("the copy differs from the executable")
	}
	if st, _ := os.Stat(got); st.Mode().Perm()&0o111 == 0 {
		t.Errorf("the copy is not executable: %v", st.Mode())
	}

	// An unchanged copy is left alone: guests may be reading it.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.Chtimes(got, old, old)
	if _, err := prepareAgentBinary(storage); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(got); !st.ModTime().Equal(old) {
		t.Error("an identical copy was rewritten")
	}

	// A stale copy (an older baryon) is replaced.
	os.WriteFile(got, []byte("old baryon"), 0o755)
	if _, err := prepareAgentBinary(storage); err != nil {
		t.Fatal(err)
	}
	if !fsutil.SameContent(self, got) {
		t.Error("the stale copy was kept")
	}
}
