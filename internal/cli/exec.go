package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/htcosta/bunk/internal/agent"
)

// ExitError makes the bunk process end with a given status without printing anything: the status
// of a command run with bunk exec, as a shell would pass it on.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// abortAfter is how many signals bunk exec forwards before it gives up on a guest that does not
// react and ends the session itself.
const abortAfter = 3

func (a *app) execCmd() *cobra.Command {
	var (
		env         []string
		cwd, user   string
		tty, noTTY  bool
		wait        time.Duration
		forwardSigs = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}
	)
	cmd := &cobra.Command{
		Use:   "exec [flags] NAME [COMMAND [ARG...]]",
		Short: "Run a command in a running instance",
		Long: "Run a command inside a running instance, through the bunk agent in the guest. Without a command it\n" +
			"starts the guest's login shell. When both stdin and stdout are terminals the command gets a terminal\n" +
			"of its own (-t / -T force it either way); otherwise stdout and stderr stay separate.\n\n" +
			"bunk exits with the command's status (128+n if signal n killed it). Signals sent to bunk are passed\n" +
			"on to the command; if it ignores three of them, bunk gives up on it. Flags go before NAME; what\n" +
			"follows NAME is the command.\n\n" +
			"The instance needs the agent (bunk launch --agent), which cloud-init installs on its first boot:\n" +
			"right after launch use --wait to give the guest time. Examples:\n\n" +
			"  bunk exec web1                      # a shell\n" +
			"  bunk exec web1 systemctl status nginx\n" +
			"  bunk exec -e DEBUG=1 --cwd /srv web1 ./run.sh\n" +
			"  bunk exec --user deploy web1 ./deploy.sh\n" +
			"  bunk exec --wait 3m web1 cloud-init status --wait",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if tty && noTTY {
				return errors.New("--tty and --no-tty are exclusive")
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			useTTY := tty || (!noTTY && isTerminal(a.Stdin) && isTerminal(a.Stdout))
			argv := args[1:]
			if len(argv) > 0 && argv[0] == "--" { // "bunk exec NAME -- cmd": flag parsing already stopped at NAME
				argv = argv[1:]
			}
			req := agent.Request{Argv: argv, Env: env, Cwd: cwd, User: user, TTY: useTTY}
			if useTTY {
				req.Term = os.Getenv("TERM")
				if f, ok := a.Stdout.(*os.File); ok {
					if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil && ws.Row > 0 && ws.Col > 0 {
						req.Rows, req.Cols = ws.Row, ws.Col
					}
				}
				if req.Rows == 0 {
					req.Rows, req.Cols = 24, 80
				}
			}
			req.Version = agent.Version
			if err := req.Validate(); err != nil {
				return err // refuse before connecting
			}

			// Signals are the command's business, not ours: the daemon-wide context would end the session
			// on the first ^C, so the session has its own.
			ctx, cancel := context.WithCancel(context.WithoutCancel(cmd.Context()))
			defer cancel()
			conn, err := c.Exec(ctx, args[0], wait)
			if err != nil {
				return err
			}

			sigs := make(chan os.Signal, 8)
			signal.Notify(sigs, forwardSigs...)
			defer signal.Stop(sigs)
			forward := make(chan string, 8)
			go func() {
				n := 0
				for s := range sigs {
					if n++; n >= abortAfter {
						cancel() // the command does not react: stop waiting for it
						return
					}
					select {
					case forward <- signalName(s):
					default:
					}
				}
			}()

			var resize chan agent.Resize
			if useTTY {
				resize = make(chan agent.Resize, 1)
				defer watchResize(a.Stdout, resize)()
				defer makeRaw(a.Stdin)()
			}

			exit, err := agent.Run(ctx, conn, req, agent.IO{
				Stdin: a.Stdin, Stdout: a.Stdout, Stderr: a.Stderr, Resize: resize, Signals: forward,
			})
			switch {
			case err == nil && exit.Code != 0:
				return &ExitError{Code: exit.Code}
			case err != nil && ctx.Err() != nil:
				fmt.Fprintln(a.Stderr, "bunk: gave up on the command")
				return &ExitError{Code: 130}
			}
			return err
		},
	}
	f := cmd.Flags()
	f.SetInterspersed(false)
	f.StringArrayVarP(&env, "env", "e", nil, "environment variable for the command, KEY=value; repeatable")
	f.StringVarP(&cwd, "cwd", "w", "", "working directory in the guest (default: the user's home)")
	f.StringVarP(&user, "user", "u", "", "run as this user, NAME or UID with an optional :GROUP or :GID (default: root, or the container's own user)")
	f.BoolVarP(&tty, "tty", "t", false, "run the command on a terminal even if stdin or stdout is not one")
	f.BoolVarP(&noTTY, "no-tty", "T", false, "do not use a terminal even if stdin and stdout are")
	f.DurationVar(&wait, "wait", 0, "keep trying this long if the guest's agent does not answer yet, e.g. 2m")
	return cmd
}

func signalName(s os.Signal) string {
	switch s {
	case syscall.SIGINT:
		return "INT"
	case syscall.SIGTERM:
		return "TERM"
	case syscall.SIGHUP:
		return "HUP"
	case syscall.SIGQUIT:
		return "QUIT"
	}
	return strings.TrimPrefix(strings.ToUpper(s.String()), "SIG")
}

func isTerminal(x any) bool {
	f, ok := x.(*os.File)
	if !ok {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// watchResize sends the size of out to ch whenever the terminal is resized, until the returned
// function is called. A size not yet taken is replaced by the newer one.
func watchResize(out io.Writer, ch chan agent.Resize) (stop func()) {
	f, ok := out.(*os.File)
	if !ok {
		return func() {}
	}
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-winch:
				ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
				if err != nil || ws.Row == 0 || ws.Col == 0 {
					continue
				}
				r := agent.Resize{Rows: ws.Row, Cols: ws.Col}
				select {
				case ch <- r:
				default:
					select {
					case <-ch:
					default:
					}
					select {
					case ch <- r:
					default:
					}
				}
			case <-done:
				return
			}
		}
	}()
	return func() { signal.Stop(winch); close(done) }
}
