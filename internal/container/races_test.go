package container

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/portfwd"
)

// Start, Stop, Delete and Update each look at the container and then change it. Two of them on one instance at once used to
// interleave: a Delete that had looked ("not running") while a Start went on to create and start the container left a
// container running for an instance that no longer existed.
func TestAnOperationOnAnInstanceWaitsForTheOneBeforeIt(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	unlock, err := m.lockName(ctx(t), "web1")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.Delete(ctx(t), "web1") }()
	select {
	case err := <-done:
		t.Fatalf("Delete went on while another operation held the instance: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// another instance is not held up
	create(t, m, "other1")
	if err := m.Delete(ctx(t), "other1"); err != nil {
		t.Errorf("an operation on another instance waited: %v", err)
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Delete after the wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Delete never went on")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.opLocks) != 0 {
		t.Errorf("%d lock entries left behind", len(m.opLocks))
	}
}

func TestWaitingForAnInstanceEndsWithTheContext(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	unlock, _ := m.lockName(ctx(t), "web1")
	defer unlock()
	c, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- m.Start(c, "web1") }()
	select {
	case err := <-res:
		if err == nil {
			t.Error("Start went on although the instance was held")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start went on waiting after its context ended")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := m.opLocks["web1"].refs; n != 1 {
		t.Errorf("a waiter that gave up still counts: %d references", n)
	}
}

func TestStartAndDeleteTogetherNeverLeaveAContainerOfADeletedInstance(t *testing.T) {
	m, e := setup(t)
	for i := 0; i < 25; i++ {
		name := "race" + string(rune('a'+i))
		create(t, m, name)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); m.Start(ctx(t), name) }()
		go func() { defer wg.Done(); m.Delete(ctx(t), name) }()
		wg.Wait()
		if _, err := m.Get(ctx(t), name); err != nil { // the record is gone: so must the container be
			if c, ok := e.Get("bunk-" + name); ok && c.Status == "running" {
				t.Fatalf("round %d: the instance %s was deleted and its container is running", i, name)
			}
		} else {
			m.Stop(ctx(t), name, true)
			m.Delete(ctx(t), name)
		}
	}
}

// A stop the engine refuses leaves the container running: its ports must stay open, and its eventual exit is not one that bunk
// asked for.
func TestAFailedStopKeepsThePortsAndTheNextExitIsStillACrash(t *testing.T) {
	m, e := setup(t)
	ch, cancel := m.Subscribe()
	defer cancel()
	create(t, m, "web1")
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	f, err := portfwd.Start(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.fwds["web1"] = f
	m.mu.Unlock()
	e.Fail = func(method, path string) int {
		if strings.HasSuffix(path, "/stop") || strings.HasSuffix(path, "/kill") {
			return 500
		}
		return 0
	}
	for _, force := range []bool{false, true} {
		if _, err := m.Stop(ctx(t), "web1", force); err == nil {
			t.Fatalf("force=%v: the engine refused and Stop said nothing", force)
		}
		m.mu.Lock()
		_, ports := m.fwds["web1"]
		_, marked := m.stopping["web1"]
		m.mu.Unlock()
		if !ports {
			t.Errorf("force=%v: the ports were closed although the container is still running", force)
		}
		if marked {
			t.Errorf("force=%v: the stop is marked as asked for although it failed", force)
		}
	}
	e.Crash("bunk-web1", 3)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == "started" {
				continue
			}
			if ev.Type != "crashed" {
				t.Fatalf("the exit after a failed stop was reported as %s/%s, want crashed", ev.Type, ev.Detail)
			}
			return
		case <-deadline:
			t.Fatal("no event for the crash")
		}
	}
}

func TestASuccessfulStopClosesThePorts(t *testing.T) {
	m, _ := setup(t)
	create(t, m, "web1")
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	f, _ := portfwd.Start(nil, nil)
	m.mu.Lock()
	m.fwds["web1"] = f
	m.mu.Unlock()
	if _, err := m.Stop(ctx(t), "web1", false); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.fwds["web1"]; ok {
		t.Error("the ports of a stopped container are still open")
	}
}

// After the engine went down and came back, the old follower must be gone: two of them publish every event twice.
func TestAnEngineThatCameBackIsFollowedOnce(t *testing.T) {
	m, e := setup(t)
	ch, cancel := m.Subscribe()
	defer cancel()
	create(t, m, "web1")
	if err := m.Start(ctx(t), "web1"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	old := m.client
	m.mu.Unlock()
	m.down(old)
	if _, err := m.engine(ctx(t)); err != nil { // detected again: a new follower
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the old follower, if it lived, subscribes again by now
	for len(ch) > 0 {
		<-ch
	}
	e.Crash("bunk-web1", 3)
	crashed := 0
	timeout := time.After(1500 * time.Millisecond)
loop:
	for {
		select {
		case ev := <-ch:
			if ev.Type == "crashed" {
				crashed++
			}
		case <-timeout:
			break loop
		}
	}
	if crashed != 1 {
		t.Errorf("%d crash events, want exactly 1", crashed)
	}
}
