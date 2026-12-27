package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/agent"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/vm"
)

// maxClipboard is the most text that moves in one go. A clipboard is for a command, a URL, a few lines: more than this is a file.
const maxClipboard = 1 << 20

// guestClipboard runs one of wl-clipboard's tools ($1) in the guest, in the Wayland session of the user it is run as: the agent
// is a system service, and the clipboard belongs to the person's desktop session, which is found by its socket.
const guestClipboard = `uid=$(id -u)
XDG_RUNTIME_DIR=${BARYON_RUNTIME_DIR:-/run/user/$uid}; export XDG_RUNTIME_DIR
if [ -z "$WAYLAND_DISPLAY" ]; then
	for s in "$XDG_RUNTIME_DIR"/wayland-*; do
		case $s in *.lock) ;; *) if [ -S "$s" ]; then WAYLAND_DISPLAY=${s##*/}; break; fi ;; esac
	done
fi
[ -n "$WAYLAND_DISPLAY" ] || { echo "no Wayland session of $(id -un) in the guest: is that user logged in to the desktop?" >&2; exit 3; }
export WAYLAND_DISPLAY
command -v "$1" >/dev/null || { echo "$1 is not installed in the guest (it is in the package wl-clipboard)" >&2; exit 4; }
case $1 in
wl-copy)
	# wl-copy leaves a process behind that keeps the clipboard; it must not keep the output open, or this would not end
	err=$(mktemp) || exit 1
	"$@" >/dev/null 2>"$err"; rc=$?
	cat "$err" >&2; rm -f "$err"; exit $rc ;;
esac
exec "$@"`

// guestEnv is extra environment for the guest's clipboard tools; tests use it to point at their fake ones.
var guestEnv []string

// limitWriter keeps what is written up to max bytes and says when there was more.
type limitWriter struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); len(p) > room {
		w.over = true
		w.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (a *app) clipboardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "clipboard",
		Short: "Move text between your clipboard and a guest's",
		Long: "Copy and paste between this machine's Wayland clipboard and the clipboard of a guest that runs a Wayland desktop.\n" +
			"Nothing moves unless you ask: a guest can never change what you paste on the host by itself.\n\n" +
			"  bn clipboard send web1    # what you copied here is now on the guest's clipboard\n" +
			"  bn clipboard get web1     # what the guest copied is now on yours (or on stdout with --stdout)\n\n" +
			"It needs the baryon agent in the guest (bn launch --agent) and wl-clipboard on both sides. Text only, up to 1 MiB.\n" +
			"Bind both to keys in sway, for instance:  bindsym $mod+Shift+c exec bn clipboard get web1",
	}
	cmd.AddCommand(a.clipboardSend(), a.clipboardGet())
	return cmd
}

// guestUser is the user whose desktop session holds the guest clipboard: --user, else the image's default login.
func (a *app) guestUser(ctx context.Context, name, user string) (string, error) {
	c, err := a.client()
	if err != nil {
		return "", err
	}
	i, err := c.Get(ctx, name)
	if err != nil {
		return "", err
	}
	switch {
	case i.Kind == instance.KindContainer:
		return "", fmt.Errorf("%s is a container: it has no desktop session", i.Name)
	case i.State != vm.StateRunning:
		return "", withHint(fmt.Errorf("%s is not running", i.Name), "start it: bn start "+i.Name)
	}
	if user == "" {
		user = defaultUser(i.Image)
	}
	if user == "" {
		return "", withHint(fmt.Errorf("which user's desktop? there is no default user for the image %q", i.Image), "say it: --user NAME")
	}
	return user, nil
}

// inGuest runs a clipboard tool in the guest session of user, feeding it stdin, and returns what it printed.
func (a *app) inGuest(ctx context.Context, name, user, runtimeDir string, stdin io.Reader, tool ...string) ([]byte, error) {
	c, err := a.client()
	if err != nil {
		return nil, err
	}
	req := agent.Request{Argv: append([]string{"sh", "-c", guestClipboard, "baryon-clipboard"}, tool...), User: user, Version: agent.Version}
	req.Env = append(req.Env, guestEnv...)
	if runtimeDir != "" {
		req.Env = append(req.Env, "BARYON_RUNTIME_DIR="+runtimeDir)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	conn, err := c.Exec(ctx, name, 30*time.Second)
	if err != nil {
		return nil, err
	}
	out, errOut := &limitWriter{max: maxClipboard}, &limitWriter{max: 4096}
	exit, err := agent.Run(ctx, conn, req, agent.IO{Stdin: stdin, Stdout: out, Stderr: errOut})
	if err != nil {
		return nil, err
	}
	if exit.Code != 0 {
		msg := strings.TrimSpace(errOut.buf.String())
		if msg == "" {
			msg = fmt.Sprintf("%s exited with status %d", tool[0], exit.Code)
		}
		return nil, errors.New(msg)
	}
	if out.over {
		return nil, fmt.Errorf("the guest's clipboard is more than %d KiB: that is a file, not a clipboard", maxClipboard>>10)
	}
	return out.buf.Bytes(), nil
}

// waylandDisplay is this machine's Wayland socket name; tests replace it.
var waylandDisplay = func() string { return os.Getenv("WAYLAND_DISPLAY") }

// hostTool runs wl-copy or wl-paste on this machine.
func (a *app) hostTool(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, withHint(fmt.Errorf("%s is not installed on this machine", name), "it is in the package wl-clipboard")
	}
	if waylandDisplay() == "" {
		return nil, errors.New("this is not a Wayland session (WAYLAND_DISPLAY is not set): run it from your desktop")
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	out, errOut := &limitWriter{max: maxClipboard + 1}, &limitWriter{max: 4096} // one byte more than allowed, to see that it was
	cmd.Stdout, cmd.Stderr = out, errOut
	// wl-copy leaves a process behind that serves the clipboard; if it kept our pipes open, Run would wait for it for ever
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) { // it ended well; only its leftover process kept the pipes
		msg := strings.TrimSpace(errOut.buf.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s: %s", name, msg)
	}
	return out.buf.Bytes(), nil
}

// text checks that what moves is text of a size that makes sense.
func text(b []byte, where string) error {
	switch {
	case len(b) == 0:
		return fmt.Errorf("the clipboard %s is empty", where)
	case len(b) > maxClipboard:
		return fmt.Errorf("the clipboard %s is more than %d KiB: that is a file, not a clipboard", where, maxClipboard>>10)
	case !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0:
		return fmt.Errorf("the clipboard %s does not hold text", where)
	}
	return nil
}

func (a *app) clipboardSend() *cobra.Command {
	var user, runtimeDir string
	cmd := &cobra.Command{
		Use:               "send [flags] NAME",
		Short:             "Put your clipboard's text on the guest's clipboard",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeInstances(func(i *vm.Info) bool { return i.State == vm.StateRunning && i.Kind != instance.KindContainer }),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			user, err := a.guestUser(ctx, args[0], user)
			if err != nil {
				return err
			}
			data, err := a.hostTool(ctx, nil, "wl-paste", "--no-newline", "--type", "text")
			if err != nil {
				return withHint(err, "copy some text first")
			}
			if err := text(data, "here"); err != nil {
				return err
			}
			if _, err := a.inGuest(ctx, args[0], user, runtimeDir, bytes.NewReader(data), "wl-copy", "--type", "text/plain"); err != nil {
				return err
			}
			fmt.Fprintf(a.Stderr, "%s: %d bytes are on the clipboard of %s\n", args[0], len(data), user)
			return nil
		},
	}
	cmd.Flags().StringVarP(&user, "user", "u", "", "whose desktop session in the guest (default: the image's login user)")
	cmd.Flags().StringVar(&runtimeDir, "runtime-dir", "", "where that session keeps its Wayland socket in the guest (default: /run/user/UID)")
	return cmd
}

func (a *app) clipboardGet() *cobra.Command {
	var user, runtimeDir string
	var toStdout bool
	cmd := &cobra.Command{
		Use:               "get [flags] NAME",
		Short:             "Put the guest clipboard's text on your clipboard",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeInstances(func(i *vm.Info) bool { return i.State == vm.StateRunning && i.Kind != instance.KindContainer }),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			user, err := a.guestUser(ctx, args[0], user)
			if err != nil {
				return err
			}
			data, err := a.inGuest(ctx, args[0], user, runtimeDir, nil, "wl-paste", "--no-newline", "--type", "text")
			if err != nil {
				return withHint(err, "copy some text in the guest first")
			}
			if err := text(data, "of "+args[0]); err != nil {
				return err
			}
			if toStdout {
				_, err := a.Stdout.Write(data)
				return err
			}
			if _, err := a.hostTool(ctx, bytes.NewReader(data), "wl-copy", "--type", "text/plain"); err != nil {
				return err
			}
			fmt.Fprintf(a.Stderr, "%s: %d bytes are on your clipboard\n", args[0], len(data))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&user, "user", "u", "", "whose desktop session in the guest (default: the image's login user)")
	f.StringVar(&runtimeDir, "runtime-dir", "", "where that session keeps its Wayland socket in the guest (default: /run/user/UID)")
	f.BoolVar(&toStdout, "stdout", false, "print it instead of putting it on your clipboard, to look at it first")
	return cmd
}
