package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/htcosta/bunk/internal/client"
)

// detachKey is Ctrl-], the same key telnet and virsh console use.
const detachKey = 0x1d

func (a *app) consoleCmd() *cobra.Command {
	var noHistory, graphical, web bool
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "console NAME",
		Short: "Attach to the serial console of a running instance",
		Long: "Attach to the serial console: the guest's ttyS0, so you see the boot log and get a login prompt\n" +
			"even before the network works. Press Ctrl-] to detach; the instance keeps running.\n" +
			"Several people can attach at once. What the guest printed recently is shown first\n" +
			"(--no-history to skip it).\n\n" +
			"The guest needs a getty on ttyS0; cloud images have one. The console has no window size.\n\n" +
			"With --vnc it opens the graphical console (the instance needs vnc: true; ISO installs have it) in a\n" +
			"desktop VNC viewer (vncviewer or remote-viewer, if installed; otherwise it tells you the local port).\n" +
			"With --web it prints a URL for a browser on this host: noVNC served from the daemon on 127.0.0.1 only,\n" +
			"behind a random token, for --ttl (default 15 minutes).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			if graphical && web {
				return fmt.Errorf("--vnc and --web are exclusive")
			}
			if graphical {
				return a.consoleVNC(ctx, c, args[0])
			}
			if web {
				return a.consoleWeb(ctx, c, args[0], ttl)
			}
			conn, err := c.Console(ctx, args[0], !noHistory)
			if err != nil {
				return err
			}
			defer conn.Close()

			restore := makeRaw(a.Stdin)
			defer restore()
			fmt.Fprintf(a.Stderr, "[connected to %s: press Ctrl-] to detach]\r\n", args[0])

			go pumpInput(ctx, cancel, a.Stdin, conn)
			for {
				b, err := conn.Read(ctx)
				if err != nil {
					var ended *client.ConsoleEnded
					switch {
					case errors.As(err, &ended) && ended.Reason != "":
						fmt.Fprintf(a.Stderr, "\r\n[console closed: %s]\r\n", ended.Reason)
					case ctx.Err() != nil:
						fmt.Fprint(a.Stderr, "\r\n[detached]\r\n")
					default:
						fmt.Fprint(a.Stderr, "\r\n[console closed]\r\n")
					}
					return nil
				}
				a.Stdout.Write(b)
			}
		},
	}
	cmd.Flags().BoolVar(&web, "web", false, "open the graphical console in a browser on this host (noVNC): prints a URL")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "how long the browser session stays open with --web (default 15m, at most 8h)")
	cmd.Flags().BoolVar(&graphical, "vnc", false, "open the graphical console in a desktop VNC viewer instead")
	cmd.Flags().BoolVar(&noHistory, "no-history", false, "do not show what the guest printed before you attached")
	return cmd
}

// pumpInput sends keystrokes to the guest until the detach key is pressed or stdin ends.
func pumpInput(ctx context.Context, detach context.CancelFunc, in io.Reader, conn *client.Console) {
	buf := make([]byte, 1024)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if i := bytes.IndexByte(chunk, detachKey); i >= 0 {
				if i > 0 {
					conn.Write(ctx, chunk[:i])
				}
				detach()
				return
			}
			if conn.Write(ctx, chunk) != nil {
				return
			}
		}
		if err != nil {
			return // stdin ended: keep showing output until the console closes or the user interrupts
		}
	}
}

// makeRaw puts a terminal into raw mode (no echo, no line editing, no signals from keys, so
// every key reaches the guest) and returns the function that restores it. For anything that
// is not a terminal it does nothing.
func makeRaw(in io.Reader) (restore func()) {
	f, ok := in.(*os.File)
	if !ok {
		return func() {}
	}
	old, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if err != nil {
		return func() {}
	}
	raw := *old
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
	if unix.IoctlSetTermios(int(f.Fd()), unix.TCSETS, &raw) != nil {
		return func() {}
	}
	return func() { unix.IoctlSetTermios(int(f.Fd()), unix.TCSETS, old) }
}
