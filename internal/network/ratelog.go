package network

import (
	"fmt"
	"sync"
	"time"
)

// A guest chooses how many messages it sends, and the daemon logs some of them (an unknown client, a bad packet, a failed
// lookup). logLimiter lets a few through per window and says how many it held back, so one guest cannot fill the journal.
const (
	logBurst  = 20
	logWindow = 10 * time.Second
)

type logLimiter struct {
	mu     sync.Mutex
	logf   func(format string, args ...any)
	now    func() time.Time // time.Now unless a test sets it
	start  time.Time
	n      int
	held   int
	burst  int
	window time.Duration
}

func newLogLimiter(logf func(string, ...any)) *logLimiter {
	return &logLimiter{logf: logf, now: time.Now, burst: logBurst, window: logWindow}
}

func (l *logLimiter) printf(format string, args ...any) {
	if l == nil || l.logf == nil {
		return
	}
	l.mu.Lock()
	now := l.now()
	var summary string
	if l.start.IsZero() || now.Sub(l.start) >= l.window {
		if l.held > 0 {
			summary = fmt.Sprintf("%d similar messages were held back in the last %s", l.held, l.window)
		}
		l.start, l.n, l.held = now, 0, 0
	}
	pass := l.n < l.burst
	if pass {
		l.n++
	} else {
		l.held++
	}
	l.mu.Unlock()
	if summary != "" {
		l.logf("%s", summary)
	}
	if pass {
		l.logf(format, args...)
	}
}
