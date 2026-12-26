package vnc

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const banner = "RFB 003.008\n"

// fakeConsole is a console that says the RFB banner and then echoes.
func fakeConsole(_ context.Context, name string) (net.Conn, error) {
	if name == "broken" {
		return nil, errors.New("the console is gone")
	}
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		c2.Write([]byte(banner))
		io.Copy(c2, c2)
	}()
	return c1, nil
}

func newWeb(t *testing.T) *Web {
	t.Helper()
	w := &Web{Dial: fakeConsole, Logf: t.Logf}
	t.Cleanup(w.Close)
	return w
}

func open(t *testing.T, w *Web, ttl time.Duration) (*WebSession, *url.URL) {
	t.Helper()
	s, err := w.Open("vm1", ttl)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	return s, u
}

// client never follows redirects on its own, so each step can be looked at.
func client(jar http.CookieJar) *http.Client {
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 10 * time.Second}
}

func TestEmbeddedAssetsAreExactlyTheRecordedUpstreamFiles(t *testing.T) {
	want := map[string]string{}
	b, err := fs.ReadFile(Assets(), "SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok {
			t.Fatalf("bad line %q", sc.Text())
		}
		want[strings.TrimPrefix(name, "./")] = sum
	}
	got := map[string]string{}
	err = fs.WalkDir(Assets(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == "SHA256SUMS" {
			return err
		}
		data, err := fs.ReadFile(Assets(), p)
		if err != nil {
			return err
		}
		h := sha256.Sum256(data)
		got[p] = hex.EncodeToString(h[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for p, sum := range want {
		if got[p] != sum {
			t.Errorf("%s: %q, recorded %q", p, got[p], sum)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("%s is embedded but not recorded", p)
		}
	}
	for _, p := range []string{"vnc_lite.html", "core/rfb.js", "vendor/pako/lib/zlib/inflate.js", "licenses/LICENSE.MPL-2.0", "licenses/pako-LICENSE-MIT.txt", "SOURCE.txt"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s is missing", p)
		}
	}
	// What was left out on purpose (licences that need more than a notice, and what is not used).
	for p := range got {
		if strings.HasPrefix(p, "app/") || strings.HasSuffix(p, ".png") || strings.HasSuffix(p, ".svg") || strings.Contains(p, "Orbitron") {
			t.Errorf("%s should not be vendored", p)
		}
	}
}

func TestTheTokenBecomesACookieAndLeavesTheAddress(t *testing.T) {
	w := newWeb(t)
	s, u := open(t, w, time.Minute)
	if !strings.HasPrefix(s.URL, "http://127.0.0.1:") || u.Query().Get("token") == "" {
		t.Fatalf("url = %s", s.URL)
	}
	jar, _ := cookiejar.New(nil)
	c := client(jar)
	resp, err := c.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/vnc_lite.html?") || strings.Contains(loc, "token") || !strings.Contains(loc, "path=websockify") {
		t.Fatalf("status %d, Location %q", resp.StatusCode, loc)
	}
	ck := resp.Cookies()
	if len(ck) != 1 || !ck[0].HttpOnly || ck[0].SameSite != http.SameSiteStrictMode || ck[0].Value != u.Query().Get("token") {
		t.Fatalf("cookies = %+v", ck)
	}

	page, err := c.Get("http://" + u.Host + loc)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != 200 || !strings.Contains(string(body), "noVNC") || !strings.HasPrefix(page.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("page: %d %q", page.StatusCode, page.Header.Get("Content-Type"))
	}
	js, err := c.Get("http://" + u.Host + "/core/rfb.js")
	if err != nil {
		t.Fatal(err)
	}
	js.Body.Close()
	if js.StatusCode != 200 || !strings.Contains(js.Header.Get("Content-Type"), "javascript") { // module scripts need a JavaScript type
		t.Fatalf("rfb.js: %d %q", js.StatusCode, js.Header.Get("Content-Type"))
	}
	for k, want := range map[string]string{"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Content-Type-Options": "nosniff"} {
		if page.Header.Get(k) != want {
			t.Errorf("%s = %q", k, page.Header.Get(k))
		}
	}
	csp := page.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Errorf("csp = %q", csp)
	}
}

func TestNothingIsServedWithoutTheToken(t *testing.T) {
	w := newWeb(t)
	_, u := open(t, w, time.Minute)
	c := client(nil)
	for _, path := range []string{"/", "/vnc_lite.html", "/core/rfb.js", "/websockify", "/SOURCE.txt", "/?token=wrong", "/?token="} {
		resp, err := c.Get("http://" + u.Host + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s without the token: %d", path, resp.StatusCode)
		}
	}
	// A cookie with the wrong value is no better.
	req, _ := http.NewRequest("GET", "http://"+u.Host+"/vnc_lite.html", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: "guess"})
	resp, _ := c.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a wrong cookie: %d", resp.StatusCode)
	}
}

func TestARequestForAnotherHostNameIsRefused(t *testing.T) {
	w := newWeb(t)
	_, u := open(t, w, time.Minute)
	port := u.Port()
	c := client(nil)
	tok := u.Query().Get("token")
	for host, want := range map[string]int{
		"127.0.0.1:" + port:    http.StatusFound,
		"localhost:" + port:    http.StatusFound,
		"evil.example:" + port: http.StatusForbidden, // DNS rebinding: the name is the attacker's, the address is ours
		"127.0.0.1":            http.StatusForbidden,
		"127.0.0.1:1":          http.StatusForbidden,
	} {
		req, _ := http.NewRequest("GET", "http://"+u.Host+"/?token="+tok, nil)
		req.Host = host
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %q: %d, want %d", host, resp.StatusCode, want)
		}
	}
}

func cookieHeader(u *url.URL) http.Header {
	return http.Header{"Cookie": {cookieName + "=" + u.Query().Get("token")}}
}

func TestTheWebSocketReachesTheConsole(t *testing.T) {
	w := newWeb(t)
	_, u := open(t, w, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+u.Host+"/websockify", &websocket.DialOptions{
		HTTPHeader: cookieHeader(u), Subprotocols: []string{"binary"}, // what noVNC asks for; the server must pick it or the browser fails
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != "binary" {
		t.Errorf("subprotocol = %q", ws.Subprotocol())
	}
	_, msg, err := ws.Read(ctx)
	if err != nil || string(msg) != banner {
		t.Fatalf("got %q, %v", msg, err)
	}
	payload := []byte{0, 0xff, 0x80, 'R'}
	ws.Write(ctx, websocket.MessageBinary, payload)
	_, back, err := ws.Read(ctx)
	if err != nil || string(back) != string(payload) {
		t.Fatalf("echo %v, %v", back, err)
	}
}

func TestTheWebSocketNeedsTheCookieAndTheRightOrigin(t *testing.T) {
	w := newWeb(t)
	_, u := open(t, w, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, resp, err := websocket.Dial(ctx, "ws://"+u.Host+"/websockify", nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("without the cookie: %v %v", resp, err)
	}
	// A page on another site cannot use the cookie from this one: the Origin does not match the Host.
	h := cookieHeader(u)
	h.Set("Origin", "http://evil.example")
	if _, resp, err := websocket.Dial(ctx, "ws://"+u.Host+"/websockify", &websocket.DialOptions{HTTPHeader: h}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("from another origin: %v %v", resp, err)
	}
	h.Set("Origin", "http://"+u.Host)
	ws, _, err := websocket.Dial(ctx, "ws://"+u.Host+"/websockify", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("from the page's own origin: %v", err)
	}
	ws.CloseNow()
}

func TestAConsoleThatCannotBeReachedIsABadGateway(t *testing.T) {
	w := newWeb(t)
	s, err := w.Open("broken", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(s.URL)
	_, resp, err := websocket.Dial(context.Background(), "ws://"+u.Host+"/websockify", &websocket.DialOptions{HTTPHeader: cookieHeader(u)})
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got %v %v", resp, err)
	}
}

func TestASessionEndsWhenItsTimeIsUp(t *testing.T) {
	w := newWeb(t)
	_, u := open(t, w, 700*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+u.Host+"/websockify", &websocket.DialOptions{HTTPHeader: cookieHeader(u)})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.Read(ctx) // the banner
	// An open console is cut off, with a reason.
	_, _, err = ws.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.StatusGoingAway {
		t.Fatalf("read after expiry: %v", err)
	}
	waitFor(t, func() bool { return w.Sessions() == 0 })
	if _, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
		t.Error("the port is still open after the session ended")
	}
}

func TestCloseEndsEverythingAndRefusesNewSessions(t *testing.T) {
	w := &Web{Dial: fakeConsole}
	_, u := open(t, w, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+u.Host+"/websockify", &websocket.DialOptions{HTTPHeader: cookieHeader(u)})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.Read(ctx)
	w.Close()
	if _, _, err := ws.Read(ctx); err == nil {
		t.Error("the connection survived Close")
	}
	if w.Sessions() != 0 {
		t.Errorf("%d sessions left", w.Sessions())
	}
	if _, err := w.Open("vm1", time.Minute); err == nil {
		t.Error("a session was opened after Close")
	}
	w.Close() // harmless twice
}

func TestLimits(t *testing.T) {
	w := newWeb(t)
	if _, err := w.Open("vm1", MaxWebTTL+time.Second); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("ttl: %v", err)
	}
	s, err := w.Open("vm1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(s.Expires); left < DefaultWebTTL-time.Minute || left > DefaultWebTTL {
		t.Errorf("default ttl: %s left", left)
	}
	for i := 1; i < maxWebSession; i++ {
		if _, err := w.Open("vm1", time.Minute); err != nil {
			t.Fatalf("session %d: %v", i+1, err)
		}
	}
	if _, err := w.Open("vm1", time.Minute); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Errorf("the session over the limit: %v", err)
	}
}

func TestEverySessionHasItsOwnPortAndToken(t *testing.T) {
	w := newWeb(t)
	a, ua := open(t, w, time.Minute)
	b, ub := open(t, w, time.Minute)
	if a.URL == b.URL || ua.Port() == ub.Port() || ua.Query().Get("token") == ub.Query().Get("token") || len(ua.Query().Get("token")) != 64 {
		t.Errorf("%s vs %s", a.URL, b.URL)
	}
	// One session's token does not open another's.
	req, _ := http.NewRequest("GET", "http://"+ub.Host+"/?token="+ua.Query().Get("token"), nil)
	resp, _ := client(nil).Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("another session's token: %d", resp.StatusCode)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
