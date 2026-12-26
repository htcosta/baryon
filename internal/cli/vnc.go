package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/vnc"
)

// vncViewers are the desktop viewers looked for on PATH, in order. A variable so tests can
// point it at stand-ins.
var vncViewers = []string{"vncviewer", "remote-viewer", "xtigervncviewer"}

// viewerArgs are the arguments that make a viewer connect to a loopback port.
func viewerArgs(bin string, port int) []string {
	if filepath.Base(bin) == "remote-viewer" {
		return []string{fmt.Sprintf("vnc://127.0.0.1:%d", port)}
	}
	return []string{fmt.Sprintf("127.0.0.1::%d", port)} // TigerVNC and TightVNC: host::port is a port, host:N a display
}

// consoleVNC connects a desktop VNC viewer to a VM's graphical console. The daemon only offers it
// on its unix socket, so the CLI opens a TCP port on 127.0.0.1 for the viewer: for one connection
// only, because that port, unlike the socket, is open to every user of this host.
func (a *app) consoleVNC(ctx context.Context, c *client.Client, name string) error {
	// Connect first: an instance that is stopped or has no graphics is reported before a viewer is started.
	conn, err := c.VNC(ctx, name)
	if err != nil {
		return err
	}
	defer conn.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port

	viewer := ""
	for _, v := range vncViewers {
		if p, err := exec.LookPath(v); err == nil {
			viewer = p
			break
		}
	}

	bridged := make(chan struct{})
	go func() {
		defer close(bridged)
		tc, err := l.Accept()
		if err != nil {
			return
		}
		l.Close() // nobody else gets in
		vnc.Bridge(tc, conn)
	}()

	if viewer == "" {
		fmt.Fprintf(a.Stderr, "no VNC viewer found (tried %s). Connect one to 127.0.0.1:%d (VNC port %d, one connection); Ctrl-C to stop.\n",
			strings.Join(vncViewers, ", "), port, port)
		select {
		case <-bridged:
		case <-ctx.Done():
		}
		return nil
	}
	cmd := exec.CommandContext(ctx, viewer, viewerArgs(viewer, port)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.Stdout, a.Stderr
	fmt.Fprintf(a.Stderr, "[opening %s on 127.0.0.1:%d]\n", filepath.Base(viewer), port)
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("%s: %w", filepath.Base(viewer), err)
	}
	return nil
}

// consoleWeb asks the daemon for a browser page on a VM's graphical console and prints where it is.
func (a *app) consoleWeb(ctx context.Context, c *client.Client, name string, ttl time.Duration) error {
	sess, err := c.OpenVNCWeb(ctx, name, ttl)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "%s\n", sess.URL)
	fmt.Fprintf(a.Stderr, "Open it in a browser on this host. It works until %s and only from 127.0.0.1; "+
		"the link holds the access token, so do not share it.\n", sess.Expires.Local().Format("15:04"))
	return nil
}
