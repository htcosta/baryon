package vnc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The noVNC client: only the files its lite page needs, unmodified (see novnc/SOURCE.txt).
//
//go:embed novnc
var novncFS embed.FS

// Assets returns the embedded noVNC files, rooted at the directory that holds vnc_lite.html.
func Assets() fs.FS {
	sub, err := fs.Sub(novncFS, "novnc")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return sub
}

// Web limits.
const (
	DefaultWebTTL = 15 * time.Minute
	MaxWebTTL     = 8 * time.Hour
	maxWebSession = 16
	cookieName    = "bunk_vnc"
)

// WebSession is one browser access to one VM's console.
type WebSession struct {
	URL     string    `json:"url"`     // open this in a browser on this host
	Expires time.Time `json:"expires"` // the page stops working then
}

// Web serves the noVNC page for graphical consoles. Each session has its own listener on
// 127.0.0.1 with a random port and a random token, and ends when its time is up.
type Web struct {
	// Dial connects to the graphical console of an instance, as the daemon's API does.
	Dial func(ctx context.Context, name string) (net.Conn, error)
	Logf func(format string, args ...any)

	mu       sync.Mutex
	sessions map[*webSession]struct{}
	closed   bool
}

type webSession struct {
	w       *Web
	name    string
	token   string
	srv     *http.Server
	ln      net.Listener
	expires time.Time
	timer   *time.Timer
	done    chan struct{} // closed when the session ends: ends its WebSocket relays too
	once    sync.Once
}

func (w *Web) logf(format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
	}
}

// Open starts a session for an instance and returns the URL to browse. ttl is how long it lasts
// (DefaultWebTTL when zero). The URL carries the token once; the page moves it into a cookie
// and drops it from the address, so it does not stay in the browser's history.
func (w *Web) Open(name string, ttl time.Duration) (*WebSession, error) {
	if ttl <= 0 {
		ttl = DefaultWebTTL
	}
	if ttl > MaxWebTTL {
		return nil, fmt.Errorf("a session may last at most %s", MaxWebTTL)
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, errors.New("the web console is shutting down")
	}
	if len(w.sessions) >= maxWebSession {
		w.mu.Unlock()
		return nil, fmt.Errorf("too many open web consoles (%d); wait for one to expire", maxWebSession)
	}
	w.mu.Unlock()

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	// Loopback only: the page and its WebSocket are reachable from this host, not from the network.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &webSession{w: w, name: name, token: hex.EncodeToString(raw[:]), ln: ln, expires: time.Now().Add(ttl), done: make(chan struct{})}
	port := ln.Addr().(*net.TCPAddr).Port
	s.srv = &http.Server{Handler: s.handler(port), ReadHeaderTimeout: 10 * time.Second}

	w.mu.Lock()
	if w.sessions == nil {
		w.sessions = map[*webSession]struct{}{}
	}
	w.sessions[s] = struct{}{}
	s.timer = time.AfterFunc(ttl, s.close) // under the lock: close, which the timer runs, takes it too
	w.mu.Unlock()
	go s.srv.Serve(ln)
	w.logf("web console for %s on 127.0.0.1:%d until %s", name, port, s.expires.Format(time.TimeOnly))
	return &WebSession{URL: fmt.Sprintf("http://127.0.0.1:%d/?token=%s", port, s.token), Expires: s.expires}, nil
}

// Close ends every session and refuses new ones.
func (w *Web) Close() {
	w.mu.Lock()
	w.closed = true
	all := make([]*webSession, 0, len(w.sessions))
	for s := range w.sessions {
		all = append(all, s)
	}
	w.mu.Unlock()
	for _, s := range all {
		s.close()
	}
}

// Sessions reports how many are open.
func (w *Web) Sessions() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.sessions)
}

func (s *webSession) close() {
	s.once.Do(func() {
		s.w.mu.Lock()
		t := s.timer
		s.w.mu.Unlock()
		if t != nil {
			t.Stop()
		}
		close(s.done) // the WebSocket relays: the HTTP server forgets a connection once it is hijacked
		s.srv.Close()
		// Only now is the session gone: when Sessions says so, the port is closed too.
		s.w.mu.Lock()
		delete(s.w.sessions, s)
		s.w.mu.Unlock()
	})
}

func (s *webSession) authorized(r *http.Request) bool {
	if c, err := r.Cookie(cookieName); err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1 {
		return true
	}
	return false
}

// hostOK refuses requests addressed to any name other than the loopback ones: a page on another
// site that makes the browser resolve its own name to 127.0.0.1 (DNS rebinding) is not served.
func hostOK(host string, port int) bool {
	p := strconv.Itoa(port)
	for _, h := range []string{"127.0.0.1:" + p, "localhost:" + p, "[::1]:" + p} {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

func (s *webSession) handler(port int) http.Handler {
	assets := http.FileServerFS(Assets())
	mux := http.NewServeMux()
	mux.HandleFunc("/websockify", func(w http.ResponseWriter, r *http.Request) {
		s.relay(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if tok := r.URL.Query().Get("token"); tok != "" {
				if subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) != 1 {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: s.expires})
			} else if !s.authorized(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			q := url.Values{"path": {"websockify"}, "scale": {"true"}} // what vnc_lite.html reads
			http.Redirect(w, r, "/vnc_lite.html?"+q.Encode(), http.StatusFound)
			return
		}
		if !s.authorized(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		assets.ServeHTTP(w, r)
	})
	return s.secure(port, mux)
}

// secure checks the Host header and adds headers that keep the page to itself.
func (s *webSession) secure(port int, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostOK(r.Host, port) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		next.ServeHTTP(w, r)
	})
}

// relay connects the browser's WebSocket to the VM's console.
func (s *webSession) relay(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	conn, err := s.w.Dial(r.Context(), s.name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer conn.Close()
	// Accept refuses a cross-origin upgrade unless the Origin matches the Host.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled, Subprotocols: []string{"binary"}})
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-s.done:
			ws.Close(websocket.StatusGoingAway, "the session ended")
			conn.Close()
		case <-ctx.Done():
		}
	}()
	Bridge(websocket.NetConn(ctx, ws, websocket.MessageBinary), conn)
}
