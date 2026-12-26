package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/instance"
)

// Exit statuses beyond 0 (done) and 1 (failed): scripts can tell these apart.
const (
	exitUsage       = 2 // a command line that does not parse
	exitNotFound    = 3 // no such instance, image or snapshot
	exitUnreachable = 4 // the daemon cannot be reached
)

// Main runs bunk with os.Args[1:] and returns the process's exit status. It is where every error is shown: with a
// hint for what to do about it where one is known, and a status that says what kind of failure it was.
func Main(ctx context.Context, o Options) int {
	root, a := build(o)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	return a.report(err)
}

// report prints err on stderr and returns the exit status for it.
func (a *app) report(err error) int {
	var exit *ExitError
	if errors.As(err, &exit) { // the status of a command run in a guest, or doctor's verdict: nothing to add
		return min(exit.Code, 255)
	}
	u := a.ui(a.Stderr)
	code := 1
	for _, e := range leaves(err) {
		msg, hint, c := explain(e)
		code = max(code, c)
		cause := e.Error()
		io.WriteString(a.Stderr, u.Error(msg, hint, cause))
	}
	return code
}

// leaves splits what errors.Join made (a command over several instances) back into the failures it holds.
func leaves(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, leaves(e)...)
		}
		return out
	}
	return []error{err}
}

// hinted is an error that knows what the person should do about it.
type hinted struct {
	err  error
	hint string
	msg  string // what to say instead of err's text, which is then shown dimmed under it; empty: err's text
}

func (h *hinted) Error() string { return h.err.Error() }
func (h *hinted) Unwrap() error { return h.err }

// withHint attaches advice to err, shown under it.
func withHint(err error, hint string) error { return &hinted{err: err, hint: hint} }

// startFailure is a launch whose instance was made but would not start: it says so, what to do about the usual
// causes, and how to try again or clean up.
func startFailure(spec instance.Spec, err error) error {
	full := fmt.Errorf("%s was created but did not start: %w", spec.Name, err)
	h := &hinted{err: full}
	_, causeHint, _ := explain(err)
	var hints []string
	if text := strings.ToLower(err.Error()); strings.Contains(text, "cannot allocate memory") || strings.Contains(text, "cannot set up guest memory") {
		h.msg = fmt.Sprintf("%s was created but did not start: the host has no room for %s of memory", spec.Name, spec.WithDefaults().Memory)
		hints = append(hints, fmt.Sprintf("give it less: bunk set %s --memory 1GiB   then: bunk start %s", spec.Name, spec.Name))
	} else {
		if causeHint != "" {
			hints = append(hints, causeHint)
		}
		hints = append(hints, "try again with: bunk start "+spec.Name)
	}
	hints = append(hints, "or remove it: bunk delete "+spec.Name)
	h.hint = strings.Join(hints, "\n")
	return h
}

// explain turns an error into a message, what to do about it (may be empty) and an exit status. The message is the
// error's own text unless the error is one that is known and there is something plainer to say; the original is
// always shown too, dimmed, so nothing is hidden.
func explain(err error) (msg, hint string, code int) {
	msg, code = err.Error(), 1
	var h *hinted
	if errors.As(err, &h) {
		_, _, c := explain(h.err) // a hint of its own does not lose the exit status
		if h.msg != "" {
			msg = h.msg
		}
		return msg, h.hint, c
	}
	var unreachable *client.UnreachableError
	var apiErr *client.Error
	text := strings.ToLower(err.Error())
	switch {
	case errors.As(err, &unreachable):
		code = exitUnreachable
		if errors.Is(err, os.ErrPermission) {
			return "not allowed to use the bunk daemon's socket",
				"add yourself to its group: sudo usermod -aG bunk $USER   (then log in again)\nor use sudo", code
		}
		return "the bunk daemon is not running",
			"start it: sudo systemctl start bunk\nor by hand: sudo bunk daemon", code
	case errors.As(err, &apiErr) && apiErr.Status == 404:
		return msg, "bunk list shows what exists", exitNotFound
	case strings.Contains(text, "cannot allocate memory"):
		return msg, "give it less memory: bunk set NAME --memory 1GiB\nor free memory on the host", code
	case strings.Contains(text, "vhost-vsock") || strings.Contains(text, "vhost_vsock"):
		return msg, "load the module: sudo modprobe vhost_vsock\nbunk doctor shows what else is missing", code
	case strings.Contains(text, "has no agent") || strings.Contains(text, "no agent"):
		return msg, "launch it with --agent (see: bunk examples), or ssh in: bunk ssh NAME", code
	case strings.Contains(text, "qemu exited before its monitor came up"):
		return msg, "the reason is in the daemon's log: journalctl -u bunk -n 50", code
	case strings.Contains(text, "unknown command") || strings.Contains(text, "unknown flag") || strings.Contains(text, "accepts ") || strings.Contains(text, "requires at least"):
		return msg, "bunk --help, or bunk COMMAND --help", exitUsage
	}
	return msg, "", code
}
