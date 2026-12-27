package vm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	consoleLogName = "console.log"
	// maxLogBytes is how big the log grows before it is moved aside; at most two files of this size are kept,
	// so a guest that prints without end cannot fill the disk.
	maxLogBytes = 4 << 20
	logPoll     = 200 * time.Millisecond
)

// logFile is the serial console's record on disk, so what a guest printed can be read after it stops, crashes
// or the daemon restarts. Writes never fail the console: a full disk loses log, not the guest's output.
type logFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
	max  int64
}

func openLog(dir string, max int64) (*logFile, error) {
	l := &logFile{path: filepath.Join(dir, consoleLogName), max: max}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *logFile) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, st.Size()
	return nil
}

// Write appends p, moving the file aside first when it has grown too big.
func (l *logFile) Write(p []byte) (int, error) {
	if l == nil {
		return len(p), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return len(p), nil
	}
	if l.size+int64(len(p)) > l.max && l.size > 0 {
		l.f.Close()
		if err := os.Rename(l.path, l.path+".1"); err == nil {
			if err := l.open(); err != nil {
				l.f = nil
				return len(p), nil
			}
		} else if err := l.open(); err != nil {
			l.f = nil
			return len(p), nil
		}
	}
	n, _ := l.f.Write(p)
	l.size += int64(n)
	return len(p), nil
}

// Mark writes a line that says what happened to the console, so the sessions in one log can be told apart.
func (l *logFile) Mark(format string, a ...any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	nonEmpty := l.size > 0
	l.mu.Unlock()
	prefix := ""
	if nonEmpty {
		prefix = "\r\n"
	}
	_, _ = l.Write([]byte(fmt.Sprintf("%s[baryon %s: %s]\r\n", prefix, time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))))
}

func (l *logFile) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
}

// LogsOptions selects what Logs returns.
type LogsOptions struct {
	Follow bool
	Tail   int // lines from the end; negative for everything
}

// Logs writes what an instance's serial console printed: the older file, then the current one. It works for a
// stopped instance (what it printed before it stopped) and, with Follow, goes on until the instance stops or ctx
// ends. Output printed while no daemon was attached (between a daemon's exit and its successor's start) is not in it.
func (m *Manager) Logs(ctx context.Context, name string, o LogsOptions, w io.Writer) error {
	dir, err := m.instanceDir(name)
	if err != nil {
		return err
	}
	if _, err := m.store.Get(name); err != nil {
		return err
	}
	path := filepath.Join(dir, consoleLogName)
	data, err := readLogs(path)
	if err != nil {
		return err
	}
	if o.Tail >= 0 {
		data = lastLines(data, o.Tail)
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if !o.Follow {
		return nil
	}
	return m.follow(ctx, name, path, w)
}

// readLogs returns the rotated log followed by the current one; a missing file is just empty.
func readLogs(path string) ([]byte, error) {
	var out []byte
	for _, p := range []string{path + ".1", path} {
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// lastLines keeps the last n lines of data (a final line without its newline counts).
func lastLines(data []byte, n int) []byte {
	if n <= 0 {
		return nil
	}
	end := len(data)
	if end > 0 && data[end-1] == '\n' {
		end--
	}
	for ; n > 0; n-- {
		i := bytes.LastIndexByte(data[:end], '\n')
		if i < 0 {
			return data
		}
		end = i
	}
	return data[end+1:]
}

// follow copies what is appended to the log from here on, across rotations, until the instance has stopped
// and nothing more is coming, or ctx ends.
func (m *Manager) follow(ctx context.Context, name, path string, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var pos int64
	if f != nil {
		pos, _ = f.Seek(0, io.SeekEnd)
	}
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	for {
		progressed := false
		if f == nil { // not created yet
			f, _ = os.Open(path)
		}
		if f != nil {
			st, err := f.Stat()
			cur, cerr := os.Stat(path)
			switch {
			case err == nil && cerr == nil && !os.SameFile(st, cur): // moved aside and replaced: finish the old one, then the new
				if err := copyRest(f, pos, w); err != nil {
					return err
				}
				f.Close()
				f, pos = nil, 0
				continue
			case err == nil && st.Size() > pos:
				n, err := copyFrom(f, pos, w)
				pos += n
				if err != nil {
					return err
				}
				progressed = n > 0
			}
		}
		if !progressed {
			if !m.isRunning(name) {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(logPoll):
			}
		} else if ctx.Err() != nil {
			return nil
		}
	}
}

func copyFrom(f *os.File, pos int64, w io.Writer) (int64, error) {
	return io.Copy(w, bufio.NewReader(io.NewSectionReader(f, pos, 1<<62)))
}

func copyRest(f *os.File, pos int64, w io.Writer) error {
	_, err := copyFrom(f, pos, w)
	return err
}
