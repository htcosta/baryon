package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

// read collects output from a session until want appears or the wait ends.
func read(t *testing.T, s *ConsoleSession, want string) string {
	t.Helper()
	var got bytes.Buffer
	timeout := time.After(5 * time.Second)
	for !strings.Contains(got.String(), want) {
		select {
		case b, ok := <-s.Out():
			if !ok {
				t.Fatalf("console ended (%v) before %q; got %q", s.Err(), want, got.String())
			}
			got.Write(b)
		case <-timeout:
			t.Fatalf("no %q on the console; got %q", want, got.String())
		}
	}
	return got.String()
}

func TestConsoleShowsHistoryThenLiveOutputAndAcceptsInput(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	s, err := e.m.Console("web1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	read(t, s, "fake qemu console") // printed at boot, before this viewer attached
	if _, err := s.Write([]byte("uname\n")); err != nil {
		t.Fatal(err)
	}
	read(t, s, "echo: uname")
}

func TestConsoleWithoutHistoryOnlyShowsWhatComesAfter(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	// let the banner reach the hub first
	first, _ := e.m.Console("web1", true)
	read(t, first, "fake qemu console")
	defer first.Close()

	s, err := e.m.Console("web1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Write([]byte("x\n"))
	if got := read(t, s, "echo: x"); strings.Contains(got, "fake qemu console") {
		t.Errorf("history was replayed: %q", got)
	}
}

func TestSeveralViewersSeeTheSameOutput(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	a, _ := e.m.Console("web1", true)
	b, _ := e.m.Console("web1", true)
	defer a.Close()
	defer b.Close()
	a.Write([]byte("ping\n"))
	read(t, a, "echo: ping")
	read(t, b, "echo: ping")
}

func TestConsoleEndsWhenTheInstanceStops(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	e.m.Start(context.Background(), "web1")
	s, _ := e.m.Console("web1", false)
	if _, err := e.m.Stop(context.Background(), "web1", false); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-s.Out():
		for ok {
			_, ok = <-s.Out()
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if !errors.Is(s.Err(), ErrConsoleClosed) {
		t.Errorf("Err = %v", s.Err())
	}
	if _, err := s.Write([]byte("x")); err == nil {
		t.Error("writing to a stopped instance succeeded")
	}
	if _, err := e.m.Console("web1", true); !errors.Is(err, ErrNotRunning) {
		t.Errorf("attach after stop: %v", err)
	}
}

func TestConsoleOfAStoppedInstance(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	if _, err := e.m.Console("web1", true); !errors.Is(err, ErrNotRunning) {
		t.Errorf("err = %v", err)
	}
}

func TestConsoleOfAnUnknownInstanceIsNotFoundNotStopped(t *testing.T) {
	e := newEnv(t, "")
	if _, err := e.m.Console("nope", true); !errors.Is(err, instance.ErrNotFound) || errors.Is(err, ErrNotRunning) {
		t.Errorf("err = %v", err)
	}
}

func TestAViewerThatFallsBehindIsCutOffWithoutHurtingOthers(t *testing.T) {
	guest, host := net.Pipe()
	c := &console{conn: host, viewers: map[*ConsoleSession]struct{}{}}
	go c.pump()
	slow, _ := c.attach(false)
	fast, _ := c.attach(false)

	done := make(chan struct{})
	var fastGot atomic.Int64
	go func() {
		defer close(done)
		for b := range fast.Out() {
			fastGot.Add(int64(len(b)))
		}
	}()
	for i := 0; i < viewerBacklog+50; i++ {
		if _, err := guest.Write([]byte("0123456789")); err != nil {
			t.Fatal(err)
		}
		// "Fast" must not depend on how busy the machine is: never run more than a chunk or two
		// ahead of it, or a loaded CI runner starves the reader and it overflows like the slow one.
		deadline := time.Now().Add(10 * time.Second)
		for fastGot.Load() < int64(10*i) {
			if time.Now().After(deadline) {
				t.Fatalf("the fast viewer stopped reading at %d of %d bytes", fastGot.Load(), 10*i)
			}
			runtime.Gosched()
		}
	}
	guest.Close()
	<-done
	if got := fastGot.Load(); got != int64(10*(viewerBacklog+50)) {
		t.Errorf("the fast viewer got %d bytes, want %d", got, 10*(viewerBacklog+50))
	}
	n := 0
	for range slow.Out() {
		n++
	}
	if n > viewerBacklog || slow.Err() == nil || errors.Is(slow.Err(), ErrConsoleClosed) {
		t.Errorf("slow viewer: %d chunks, err %v (want it cut off, with its own reason)", n, slow.Err())
	}
}

func TestHistoryIsBounded(t *testing.T) {
	guest, host := net.Pipe()
	c := &console{conn: host, viewers: map[*ConsoleSession]struct{}{}}
	go c.pump()
	chunk := bytes.Repeat([]byte("a"), 4096)
	for i := 0; i < historySize/4096+10; i++ {
		guest.Write(chunk)
	}
	guest.Write([]byte("THE-END"))
	guest.Close()
	for { // wait for the pump to finish
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.recent(); len(r) != historySize || !bytes.HasSuffix(r, []byte("THE-END")) {
		t.Errorf("history is %d bytes (want %d), suffix %q", len(r), historySize, r[len(r)-7:])
	}
	if len(c.history) >= 2*historySize {
		t.Errorf("the buffer holds %d bytes: it must be cut back before twice the history", len(c.history))
	}
}

// Fast output must not cost a copy of the whole history per chunk, nor an allocation.
func TestPublishingToAFullHistoryDoesNotAllocateOrCopyItAll(t *testing.T) {
	c := &console{viewers: map[*ConsoleSession]struct{}{}}
	chunk := bytes.Repeat([]byte("x"), 4096)
	for i := 0; i < 3*historySize/4096; i++ { // fill, and let the buffer reach its working size
		c.publish(chunk)
	}
	if allocs := testing.AllocsPerRun(200, func() { c.publish(chunk) }); allocs > 0.5 {
		t.Errorf("%.1f allocations per chunk once the history is full", allocs)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.recent()) != historySize {
		t.Errorf("recent = %d bytes", len(c.recent()))
	}
}

func TestANewViewerGetsTheLastOfTheHistoryInOrder(t *testing.T) {
	c := &console{viewers: map[*ConsoleSession]struct{}{}}
	total := 0
	for i := 0; total < 3*historySize; i++ {
		c.publish([]byte(fmt.Sprintf("line %06d\n", i)))
		total += 12
	}
	s, err := c.attach(true)
	if err != nil {
		t.Fatal(err)
	}
	got := <-s.out
	if len(got) != historySize || !bytes.HasSuffix(got, []byte(fmt.Sprintf("line %06d\n", total/12-1))) {
		t.Fatalf("history of %d bytes, ends %q", len(got), got[len(got)-12:])
	}
	if !bytes.Contains(got, []byte("line 0")) { // a run of whole lines up to the end, contiguous
		t.Errorf("history does not look like lines")
	}
}
