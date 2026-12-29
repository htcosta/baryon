package agent

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Timings of the server; variables so tests can shorten them.
var (
	requestTimeout = 10 * time.Second // how long a peer may take to send its Request
	drainGrace     = 2 * time.Second  // how long output may keep coming after the command exited
	killGrace      = 3 * time.Second  // from hanging up on a command to killing it
	closeGrace     = 2 * time.Second  // how long the peer gets to read the exit status before we close
)

const (
	defaultPath        = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	defaultMaxSessions = 32
	outputChunk        = 32 << 10
)

// signals the host may deliver to the command.
var signals = map[string]syscall.Signal{
	"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "HUP": syscall.SIGHUP, "QUIT": syscall.SIGQUIT,
	"KILL": syscall.SIGKILL, "USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2,
}

// Signals lists the signal names a Signal frame may carry.
func Signals() []string { return []string{"INT", "TERM", "HUP", "QUIT", "KILL", "USR1", "USR2"} }

// Server runs the commands the host asks for. It runs as whoever started it (root, in a guest).
type Server struct {
	Logf        func(format string, args ...any)
	MaxSessions int                 // concurrent commands; 0 means 32
	PasswdFile  string              // where a --user is looked up; default /etc/passwd
	GroupFile   string              // default /etc/group
	Allow       func(net.Addr) bool // optional: peers it rejects are dropped before they can send anything

	once sync.Once
	sem  chan struct{}
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) init() {
	s.once.Do(func() {
		n := s.MaxSessions
		if n <= 0 {
			n = defaultMaxSessions
		}
		s.sem = make(chan struct{}, n)
	})
}

// Serve accepts connections on l until it is closed (then it returns nil).
func (s *Server) Serve(l net.Listener) error {
	s.init()
	backoff := 10 * time.Millisecond
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			s.logf("accept: %v", err)
			time.Sleep(backoff)
			backoff = min(backoff*2, time.Second)
			continue
		}
		backoff = 10 * time.Millisecond
		if s.Allow != nil && !s.Allow(c.RemoteAddr()) {
			s.logf("rejected a connection from %s", c.RemoteAddr())
			c.Close()
			continue
		}
		go s.ServeConn(NewStreamConn(c))
	}
}

// session is one running command.
type session struct {
	cmd    *exec.Cmd
	master *os.File       // the terminal, for a TTY session
	stdin  io.WriteCloser // pipe or the terminal
	outs   []func()       // stream pumps, started once the command runs
	reads  []io.Closer    // the pumps' sources, closed to end them
	exited atomic.Bool
	hung   atomic.Bool
}

// ServeConn runs one command for the peer on fc and closes fc when done.
func (s *Server) ServeConn(fc FrameConn) {
	s.init()
	defer fc.Close()

	t := time.AfterFunc(requestTimeout, func() { fc.Close() })
	f, err := fc.ReadFrame()
	if !t.Stop() {
		return // the peer was too slow and the connection has been closed
	}
	if err != nil {
		return
	}
	fail := func(format string, a ...any) {
		fc.WriteFrame(Frame{Type: TypeError, Data: []byte(fmt.Sprintf(format, a...))})
	}
	if f.Type != TypeRequest {
		fail("expected a request, got frame type %d", f.Type)
		return
	}
	var req Request
	if err := f.Decode(&req); err != nil {
		fail("bad request: %v", err)
		return
	}
	if err := req.Validate(); err != nil {
		fail("bad request: %v", err)
		return
	}

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		fail("too many commands are running in this guest")
		return
	}

	sess, msg, err := s.start(&req, fc)
	switch {
	case err != nil:
		fail("%v", err)
		return
	case msg != "":
		// The command could not be run, which the shell reports as 126/127 with a message.
		fc.WriteFrame(Frame{Type: TypeStderr, Data: []byte(msg + "\n")})
		code := 127
		if strings.Contains(msg, "permission denied") {
			code = 126
		}
		writeExit(fc, Exit{Code: code})
		return
	}
	s.logf("running %v", req.Argv)

	var pumps sync.WaitGroup
	for _, p := range sess.outs {
		pumps.Add(1)
		go func() { defer pumps.Done(); p() }()
	}

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		exit := sess.wait()
		drained := make(chan struct{})
		go func() { pumps.Wait(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(drainGrace): // something that outlived the command still holds the stream
			sess.closeOutputs()
			<-drained
		}
		if sess.hung.Load() {
			return // the peer is gone
		}
		writeExit(fc, exit)
		time.AfterFunc(closeGrace, func() { fc.Close() })
	}()

	sess.serveInput(fc)
	<-finished
}

func writeExit(fc FrameConn, e Exit) {
	if f, err := NewFrame(TypeExit, e); err == nil {
		fc.WriteFrame(f)
	}
}

// StdinQueue holds input the command has not taken yet. The host's window bounds it: Push refuses
// what would exceed StdinWindow, and the consumer calls Taken once the command has read some.
type StdinQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []StdinItem
	bytes  int // counted against the window
	closed bool
}

type StdinItem struct {
	Data    []byte
	Counted bool // part of the window: acknowledged once written
}

func NewStdinQueue() *StdinQueue {
	q := &StdinQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// Push queues input; it reports false if that would exceed the window, which a well-behaved
// host never does.
func (q *StdinQueue) Push(data []byte, counted bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if counted {
		if len(data) == 0 {
			return true // nothing to take, so nothing the window could bound: queueing it would let a host fill the memory with empty frames
		}
		if q.bytes+len(data) > StdinWindow {
			return false
		}
		q.bytes += len(data)
	}
	q.items = append(q.items, StdinItem{data, counted})
	q.cond.Signal()
	return true
}

func (q *StdinQueue) Pop() (StdinItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return StdinItem{}, false
	}
	it := q.items[0]
	q.items = q.items[1:]
	return it, true
}

func (q *StdinQueue) Taken(n int) {
	q.mu.Lock()
	q.bytes -= n
	q.mu.Unlock()
}

func (q *StdinQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

// serveInput relays the host's frames to the command until the host goes away or the command ends.
func (sess *session) serveInput(fc FrameConn) {
	q := NewStdinQueue()
	stdinDone := make(chan struct{})
	go func() { // a command that does not read its stdin must not hold up resizes and signals
		defer close(stdinDone)
		broken := false
		for {
			it, ok := q.Pop()
			if !ok {
				break
			}
			if !broken {
				if _, err := sess.stdin.Write(it.Data); err != nil {
					broken = true // the command will not read any more: take and discard the rest
				}
			}
			if it.Counted {
				q.Taken(len(it.Data))
				var ack [4]byte
				binary.BigEndian.PutUint32(ack[:], uint32(len(it.Data)))
				fc.WriteFrame(Frame{Type: TypeStdinAck, Data: ack[:]})
			}
		}
		if sess.master == nil {
			sess.stdin.Close() // the command sees end of file
		}
	}()
	defer func() { q.Close(); <-stdinDone }()
	stdinOpen := true

	for {
		f, err := fc.ReadFrame()
		if err != nil {
			sess.hangup()
			return
		}
		switch f.Type {
		case TypeStdin:
			if !stdinOpen {
				continue
			}
			if !q.Push(f.Data, true) {
				sess.hangup() // sent more than the window allows
				return
			}
		case TypeStdinEOF:
			if stdinOpen {
				stdinOpen = false
				if sess.master != nil {
					q.Push([]byte{0x04}, false) // end of file, as typed at a terminal
				} else {
					q.Close()
				}
			}
		case TypeResize:
			var r Resize
			if sess.master != nil && f.Decode(&r) == nil && r.Rows > 0 && r.Cols > 0 {
				_ = setWinsize(sess.master, r.Rows, r.Cols)
			}
		case TypeSignal:
			var sg Signal
			if f.Decode(&sg) == nil {
				if n, ok := signals[strings.TrimPrefix(strings.ToUpper(sg.Name), "SIG")]; ok {
					sess.signal(n)
				}
			}
		default:
			sess.hangup() // not a frame a host sends: do not carry on with a confused peer
			return
		}
	}
}

// signal delivers n to the command's process group, the way a terminal delivers ^C.
func (sess *session) signal(n syscall.Signal) {
	if sess.exited.Load() {
		return
	}
	syscall.Kill(-sess.cmd.Process.Pid, n)
}

// hangup ends a command whose peer has gone: a hang-up first, a kill if it ignores that.
func (sess *session) hangup() {
	if sess.exited.Load() || !sess.hung.CompareAndSwap(false, true) {
		return
	}
	if sess.master != nil {
		sess.master.Close() // the kernel hangs up the terminal
	}
	sess.signal(syscall.SIGHUP)
	sess.signal(syscall.SIGCONT) // a stopped command would never see the hang-up
	time.AfterFunc(killGrace, func() { sess.signal(syscall.SIGKILL) })
}

func (sess *session) closeOutputs() {
	if sess.master != nil {
		sess.master.Close()
	}
	for _, r := range sess.reads {
		r.Close()
	}
}

// wait reaps the command and says how it ended.
func (sess *session) wait() Exit {
	err := sess.cmd.Wait()
	sess.exited.Store(true)
	var e Exit
	if ws, ok := sess.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		e.Signal = signalName(ws.Signal())
		e.Code = 128 + int(ws.Signal())
		return e
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			e.Code = ee.ExitCode()
		} else {
			e.Code = 1
		}
	}
	return e
}

func signalName(s syscall.Signal) string {
	for name, n := range signals {
		if n == s {
			return name
		}
	}
	return fmt.Sprintf("%d", int(s))
}

// start runs the requested command. A problem with the command itself (not found, not
// executable) comes back as msg, which the caller reports like a shell would; any other
// failure is err.
func (s *Server) start(req *Request, fc FrameConn) (_ *session, msg string, err error) {
	env := baseEnv()
	var id *identity
	if req.User != "" {
		passwd, group := s.PasswdFile, s.GroupFile
		if passwd == "" {
			passwd = passwdFile
		}
		if group == "" {
			group = groupFile
		}
		if id, err = resolveUser(req.User, passwd, group); err != nil {
			return nil, "baryon: " + err.Error(), nil
		}
		for _, kv := range []string{"HOME=" + id.home, "USER=" + id.name, "LOGNAME=" + id.name, "SHELL=" + id.shell} {
			env = setEnv(env, kv)
		}
	}
	for _, e := range req.Env {
		env = setEnv(env, e)
	}
	if req.TTY {
		term := req.Term
		if term == "" {
			term = "xterm"
		}
		env = setEnv(env, "TERM="+term)
	}

	argv := req.Argv
	if len(argv) == 0 {
		argv = []string{envValue(env, "SHELL")}
		if req.TTY {
			argv = append(argv, "-l")
		}
	}
	path, err := lookPath(argv[0], envValue(env, "PATH"))
	if err != nil {
		return nil, fmt.Sprintf("baryon: %s: %v", argv[0], err), nil
	}

	cwd := req.Cwd
	if cwd == "" {
		cwd = envValue(env, "HOME")
		if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
			cwd = "/"
		}
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return nil, "", fmt.Errorf("cannot use %q as the working directory: no such directory", cwd)
	}
	cmd := &exec.Cmd{Path: path, Args: argv, Env: env, Dir: cwd}

	sess := &session{cmd: cmd}
	var closers []io.Closer // our copies of the child's ends, closed once it has started
	defer func() {
		for _, c := range closers {
			c.Close()
		}
		if err != nil || msg != "" {
			if sess.master != nil {
				sess.master.Close()
			}
		}
	}()

	if req.TTY {
		master, slave, err := openPTY(req.Rows, req.Cols)
		if err != nil {
			return nil, "", err
		}
		sess.master, sess.stdin = master, master
		closers = append(closers, slave)
		if id != nil { // the terminal belongs to the user it is for, as login would make it
			if err := slave.Chown(int(id.uid), int(id.gid)); err != nil {
				master.Close()
				return nil, "", fmt.Errorf("give the terminal to %s: %w", id.name, err)
			}
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		sess.outs = []func(){func() { pump(master, TypeStdout, fc, sess) }}
	} else {
		inR, inW, err := os.Pipe()
		if err != nil {
			return nil, "", err
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			inR.Close()
			inW.Close()
			return nil, "", err
		}
		errR, errW, err := os.Pipe()
		if err != nil {
			inR.Close()
			inW.Close()
			outR.Close()
			outW.Close()
			return nil, "", err
		}
		closers = append(closers, inR, outW, errW)
		sess.stdin = inW
		cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		sess.reads = []io.Closer{outR, errR}
		sess.outs = []func(){
			func() { defer outR.Close(); pump(outR, TypeStdout, fc, sess) },
			func() { defer errR.Close(); pump(errR, TypeStderr, fc, sess) },
		}
		defer func() {
			if err != nil || msg != "" {
				inW.Close()
				outR.Close()
				errR.Close()
			}
		}()
	}

	if id != nil {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		// Only root may change its groups; anyone else (a test) can only keep its own.
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: id.uid, Gid: id.gid, Groups: id.groups, NoSetGroups: os.Geteuid() != 0}
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Sprintf("baryon: %s: permission denied", argv[0]), nil
		}
		return nil, fmt.Sprintf("baryon: %s: %v", argv[0], err), nil
	}
	return sess, "", nil
}

// pump copies a stream of the command's output to the host. If the host cannot be written to
// any more it hangs up the command.
func pump(r io.Reader, t byte, fc FrameConn, sess *session) {
	buf := make([]byte, outputChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if werr := fc.WriteFrame(Frame{Type: t, Data: buf[:n]}); werr != nil {
				sess.hangup()
				return
			}
		}
		if err != nil {
			return // end of output; for a terminal that is EIO once the last slave is closed
		}
	}
}

// baseEnv is the environment of a command before the request's own variables: what a login
// would set, as the agent itself may be started with next to nothing.
func baseEnv() []string {
	env := []string{"PATH=" + defaultPath, "HOME=/", "SHELL=" + loginShell()}
	if u, err := user.Current(); err == nil {
		env = setEnv(env, "HOME="+u.HomeDir)
		env = setEnv(env, "USER="+u.Username)
		env = setEnv(env, "LOGNAME="+u.Username)
	}
	return env
}

func setEnv(env []string, kv string) []string {
	k, _, _ := strings.Cut(kv, "=")
	for i, e := range env {
		if ek, _, _ := strings.Cut(e, "="); ek == k {
			env[i] = kv
			return env
		}
	}
	return append(env, kv)
}

func envValue(env []string, key string) string {
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == key {
			return v
		}
	}
	return ""
}

// loginShell is the current user's shell from /etc/passwd, or /bin/sh.
func loginShell() string {
	if u, err := user.Current(); err == nil {
		if f, err := os.Open("/etc/passwd"); err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				p := strings.Split(sc.Text(), ":")
				if len(p) >= 7 && p[2] == u.Uid && filepath.IsAbs(p[6]) {
					if st, err := os.Stat(p[6]); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
						return p[6]
					}
				}
			}
		}
	}
	return "/bin/sh"
}

// lookPath finds an executable like a shell does, searching the command's own PATH rather than
// the agent's.
func lookPath(file, pathEnv string) (string, error) {
	check := func(p string) error {
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		if st.IsDir() {
			return errors.New("is a directory")
		}
		if st.Mode()&0o111 == 0 {
			return os.ErrPermission
		}
		return nil
	}
	if strings.Contains(file, "/") {
		if err := check(file); err != nil {
			return "", fmtLookErr(err)
		}
		return file, nil
	}
	for _, dir := range strings.Split(pathEnv, ":") {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		if check(p) == nil {
			return p, nil
		}
	}
	return "", errors.New("command not found")
}

func fmtLookErr(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return errors.New("no such file or directory")
	case errors.Is(err, os.ErrPermission):
		return errors.New("permission denied")
	}
	return err
}
