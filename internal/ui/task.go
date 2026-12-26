package ui

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

var (
	spinnerUnicode = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	spinnerASCII   = []string{"-", "\\", "|", "/"}
)

// Task is one step of something that takes a while. On a terminal it shows a spinner and the current message on
// one line that Done or Fail then replaces with the result; anywhere else nothing is printed until the result,
// so a log has one line per step and no redraws.
type Task struct {
	u    UI
	w    io.Writer
	tick time.Duration

	mu   sync.Mutex
	msg  string
	stop chan struct{}
	done chan struct{}
}

// Start begins a task that is shown as msg until it ends. The terminal is only touched on a rich UI.
func (u UI) Start(w io.Writer, msg string) *Task { return u.start(w, msg, 100*time.Millisecond) }

func (u UI) start(w io.Writer, msg string, tick time.Duration) *Task {
	t := &Task{u: u, w: w, msg: msg, tick: tick, stop: make(chan struct{}), done: make(chan struct{})}
	if !u.Rich {
		close(t.done)
		return t
	}
	go t.spin()
	return t
}

func (t *Task) spin() {
	defer close(t.done)
	frames := spinnerASCII
	if t.u.Unicode {
		frames = spinnerUnicode
	}
	tk := time.NewTicker(t.tick)
	defer tk.Stop()
	for i := 0; ; i++ {
		t.mu.Lock()
		fmt.Fprintf(t.w, "\r\x1b[2K%s %s", t.u.Cyan(frames[i%len(frames)]), t.msg)
		t.mu.Unlock()
		select {
		case <-t.stop:
			return
		case <-tk.C:
		}
	}
}

// Update changes what the spinner says.
func (t *Task) Update(msg string) {
	t.mu.Lock()
	t.msg = msg
	t.mu.Unlock()
}

// Finish ends the task and prints line (a Result) in place of the spinner.
func (t *Task) Finish(line string) {
	select {
	case <-t.stop:
		return // already finished
	default:
		close(t.stop)
	}
	<-t.done
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.u.Rich {
		fmt.Fprint(t.w, "\r\x1b[2K")
	}
	fmt.Fprintln(t.w, line)
}

// Abort ends the task without a result, for a step that failed: the error says what happened, and the spinner is
// removed so it does not stay above it.
func (t *Task) Abort() {
	select {
	case <-t.stop:
		return
	default:
		close(t.stop)
	}
	<-t.done
	if t.u.Rich {
		t.mu.Lock()
		fmt.Fprint(t.w, "\r\x1b[2K")
		t.mu.Unlock()
	}
}

// Bar is a download shown as a bar on a terminal. Elsewhere callers print their own plain lines.
type Bar struct {
	u     UI
	w     io.Writer
	label string
	last  time.Time
}

// NewBar returns a bar for the download called label.
func (u UI) NewBar(w io.Writer, label string) *Bar { return &Bar{u: u, w: w, label: label} }

// Update redraws the bar, at most every 100 ms; total 0 means the size is not known.
func (b *Bar) Update(done, total int64) {
	if now := time.Now(); now.Sub(b.last) < 100*time.Millisecond && (total == 0 || done < total) {
		return
	} else {
		b.last = now
	}
	const cells = 24
	if total <= 0 {
		fmt.Fprintf(b.w, "\r\x1b[2K%s %s", b.label, b.u.Dim(Bytes(done)))
		return
	}
	n := int(int64(cells) * done / total)
	n = min(max(n, 0), cells)
	full, empty := "█", "░"
	if !b.u.Unicode {
		full, empty = "#", "."
	}
	fmt.Fprintf(b.w, "\r\x1b[2K%s %s%s %3d%%  %s", b.label, b.u.Green(strings.Repeat(full, n)), b.u.Dim(strings.Repeat(empty, cells-n)), done*100/total, b.u.Dim(Bytes(done)+" / "+Bytes(total)))
}

// Clear removes the bar, to make room for the line that replaces it.
func (b *Bar) Clear() { fmt.Fprint(b.w, "\r\x1b[2K") }
