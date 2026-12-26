//go:build integration

package vm

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/vnc"
)

// TestRealVNC starts a real q35 VM with a display and speaks the RFB protocol to it through
// Manager.DialVNC: handshake, then a request for the whole screen. The guest only needs to be
// starting: the firmware already draws on the display. Same environment as TestRealCloudInit.
func TestRealVNC(t *testing.T) {
	m, storage := realManager(t)
	golden(t, storage, "debian-13", needEnv(t, "BUNK_GOLDEN"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "vnc1", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 2, Memory: 1 * instance.GiB, VNC: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "vnc1"); err != nil {
		t.Fatal(err)
	}
	conn, err := m.DialVNC(ctx, "vnc1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Minute))

	read := func(n int) []byte {
		t.Helper()
		b := make([]byte, n)
		if _, err := io.ReadFull(conn, b); err != nil {
			t.Fatalf("reading %d bytes: %v", n, err)
		}
		return b
	}
	ver := read(12)
	t.Logf("server version %q", ver)
	if string(ver[:4]) != "RFB " {
		t.Fatalf("not an RFB server: %q", ver)
	}
	conn.Write([]byte("RFB 003.008\n"))
	n := int(read(1)[0]) // number of security types
	if n == 0 {
		t.Fatalf("the server refused the connection")
	}
	types := read(n)
	if len(types) != 1 || types[0] != 1 { // 1 is "None": QEMU's VNC has no password, the socket is the access control
		t.Fatalf("security types %v, want only None", types)
	}
	conn.Write([]byte{1})
	if res := binary.BigEndian.Uint32(read(4)); res != 0 {
		t.Fatalf("security result %d", res)
	}
	conn.Write([]byte{1}) // ClientInit: share the screen
	si := read(24)
	w, h, bpp := int(binary.BigEndian.Uint16(si[0:])), int(binary.BigEndian.Uint16(si[2:])), int(si[4])
	name := read(int(binary.BigEndian.Uint32(si[20:])))
	t.Logf("screen %dx%d, %d bpp, name %q", w, h, bpp, name)
	if w == 0 || h == 0 || bpp%8 != 0 || bpp == 0 {
		t.Fatalf("implausible screen %dx%d at %d bpp", w, h, bpp)
	}

	conn.Write([]byte{2, 0, 0, 1, 0, 0, 0, 0}) // SetEncodings: Raw only, so the pixels can be read as they are
	req := []byte{3, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(req[6:], uint16(w))
	binary.BigEndian.PutUint16(req[8:], uint16(h))
	conn.Write(req) // FramebufferUpdateRequest, not incremental: the whole screen
	hdr := read(4)
	if hdr[0] != 0 {
		t.Fatalf("expected a framebuffer update (type 0), got %d", hdr[0])
	}
	rects := int(binary.BigEndian.Uint16(hdr[2:]))
	nonzero, total := 0, 0
	for i := 0; i < rects; i++ {
		r := read(12)
		rw, rh, enc := int(binary.BigEndian.Uint16(r[4:])), int(binary.BigEndian.Uint16(r[6:])), int32(binary.BigEndian.Uint32(r[8:]))
		if enc != 0 {
			t.Fatalf("rectangle %d has encoding %d, only Raw was offered", i, enc)
		}
		px := read(rw * rh * bpp / 8)
		total += len(px)
		for _, b := range px {
			if b != 0 {
				nonzero++
			}
		}
	}
	t.Logf("%d rectangle(s), %d pixel bytes, %d not zero", rects, total, nonzero)
	if total == 0 || nonzero == 0 {
		t.Errorf("the screen is empty: nothing was drawn (or nothing came through the relay)")
	}
	conn.Close()
	// The VM keeps running when a viewer leaves, and another can connect.
	conn2, err := m.DialVNC(ctx, "vnc1")
	if err != nil {
		t.Fatalf("second viewer: %v", err)
	}
	conn2.Close()
	m.Stop(ctx, "vnc1", true)
}

// TestRealVNCInTheBrowserPath serves a real VM's display through the noVNC web server, as the
// daemon does for --web, and speaks to it the way noVNC does: a WebSocket with the "binary"
// subprotocol and the session cookie.
func TestRealVNCInTheBrowserPath(t *testing.T) {
	m, storage := realManager(t)
	golden(t, storage, "debian-13", needEnv(t, "BUNK_GOLDEN"))
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "vnc2", Image: "debian-13", Clone: instance.CloneLinked, CPUs: 2, Memory: 1 * instance.GiB, VNC: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "vnc2"); err != nil {
		t.Fatal(err)
	}
	web := &vnc.Web{Dial: m.DialVNC, Logf: t.Logf}
	defer web.Close()
	sess, err := web.Open("vnc2", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(sess.URL)
	cx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(cx, "ws://"+u.Host+"/websockify", &websocket.DialOptions{
		HTTPHeader:   http.Header{"Cookie": {"bunk_vnc=" + u.Query().Get("token")}, "Origin": {"http://" + u.Host}},
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	_, msg, err := ws.Read(cx)
	if err != nil || !strings.HasPrefix(string(msg), "RFB 003.") {
		t.Fatalf("got %q, %v", msg, err)
	}
	t.Logf("through the web server: %q", msg)
	m.Stop(ctx, "vnc2", true)
}
