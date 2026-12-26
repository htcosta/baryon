package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestLockIsExclusiveAndSaysWhoHoldsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Lock(path)
	var le *LockedError
	if !errors.As(err, &le) || le.Holder != os.Getpid() {
		t.Fatalf("a second lock must fail with the holder's pid %d, got %v", os.Getpid(), err)
	}
	if want := "locked by process " + strconv.Itoa(os.Getpid()); le.Error()[len(le.Error())-len(want):] != want {
		t.Errorf("message %q", le.Error())
	}
	release()
	again, err := Lock(path)
	if err != nil {
		t.Fatalf("after release the lock must be free: %v", err)
	}
	again()
}

func TestALeftoverLockFileLocksNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	if err := os.WriteFile(path, []byte("99999\n"), 0o600); err != nil { // a crashed holder's file
		t.Fatal(err)
	}
	release, err := Lock(path)
	if err != nil {
		t.Fatalf("a file nobody holds must not block: %v", err)
	}
	release()
}

func TestLockCannotCreateItsFileInAMissingDirectory(t *testing.T) {
	if _, err := Lock(filepath.Join(t.TempDir(), "no", "such", "x.lock")); err == nil {
		t.Error("want an error")
	}
}
