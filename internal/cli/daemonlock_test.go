package cli

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestASecondDaemonIsRefusedAndToldWhoHasTheHost(t *testing.T) {
	dir := t.TempDir() + "/run/baryon" // the runtime directory does not exist yet: the lock makes it
	release, err := lockDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = lockDaemon(dir)
	if err == nil || !strings.Contains(err.Error(), "another baryon daemon is already running") || !strings.Contains(err.Error(), "process "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("the second daemon must be refused with the first one's pid, got %v", err)
	}
	release()
	again, err := lockDaemon(dir)
	if err != nil {
		t.Fatalf("after the first daemon is gone the lock is free: %v", err)
	}
	again()
}
