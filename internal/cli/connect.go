package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/network"
	"github.com/htcosta/bunk/internal/ui"
	"github.com/htcosta/bunk/internal/vm"
)

// waitEvery is how often `bunk wait` and `bunk launch` look at an instance that is coming up. Tests shorten it.
var waitEvery = time.Second

// defaultUser is the login of an image's cloud-init default user.
func defaultUser(image string) string {
	for prefix, user := range map[string]string{"debian": "debian", "ubuntu": "ubuntu", "almalinux": "almalinux", "rocky": "rocky", "fedora": "fedora"} {
		if strings.HasPrefix(image, prefix) {
			return user
		}
	}
	return "root"
}

// sshAddr is where to reach a guest's ssh: its address on a bunk network, or the host port published to its
// port 22 (a VM on the user network has no address of its own).
func sshAddr(i *vm.Info) (host string, port int, ok bool) {
	if i.IP != "" {
		return i.IP, 22, true
	}
	for _, p := range i.PortMaps() {
		if p.GuestPort == 22 && p.Proto == "tcp" {
			h := p.HostIP
			if h == "" || h == "0.0.0.0" {
				h = "127.0.0.1"
			}
			return h, int(p.HostPort), true
		}
	}
	return "", 0, false
}

func (a *app) sshCmd() *cobra.Command {
	var user, identity string
	var strict bool
	cmd := &cobra.Command{
		Use:   "ssh NAME [-- COMMAND [ARG...]]",
		Short: "SSH into a VM",
		Long: "Open an ssh session to a running VM, at its address on a bunk network (or the host port published to its\n" +
			"port 22). The user is the image's default one (debian, almalinux ...); --user overrides it.\n\n" +
			"Host keys are not checked or remembered, because a VM that is deleted and made again comes back with the\n" +
			"same address and a new key; --strict makes ssh check them as usual.",
		Args: func(cmd *cobra.Command, args []string) error {
			n := len(args)
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				n = dash
			}
			if n != 1 {
				return fmt.Errorf("accepts 1 arg(s), received %d (a command goes after --)", n)
			}
			return nil
		},
		ValidArgsFunction: a.completeInstances(func(i *vm.Info) bool { return i.State == vm.StateRunning && i.Kind != instance.KindContainer }),
		RunE: func(cmd *cobra.Command, args []string) error {
			var remote []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				args, remote = args[:dash], args[dash:]
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			i, err := c.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			switch {
			case i.Kind == instance.KindContainer:
				return withHint(fmt.Errorf("%s is a container: it has no ssh", i.Name), "run a shell in it: bunk exec "+i.Name+" sh")
			case i.State != vm.StateRunning:
				return withHint(fmt.Errorf("%s is not running", i.Name), "start it: bunk start "+i.Name)
			}
			host, port, ok := sshAddr(i)
			if !ok {
				return withHint(fmt.Errorf("%s has no address to ssh to (network %s)", i.Name, i.Network),
					"publish its ssh port: launch it with -p 2222:22, then: ssh -p 2222 USER@127.0.0.1")
			}
			if user == "" {
				user = defaultUser(i.Image)
			}
			argv := []string{"ssh"}
			if !strict {
				argv = append(argv, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR")
			}
			if identity != "" {
				argv = append(argv, "-i", identity)
			}
			if port != 22 {
				argv = append(argv, "-p", strconv.Itoa(port))
			}
			argv = append(argv, user+"@"+host)
			argv = append(argv, remote...)

			path, err := a.SSHPath, error(nil)
			if path == "" {
				path, err = exec.LookPath("ssh")
			}
			if err != nil {
				return withHint(fmt.Errorf("ssh is not installed on this machine"), "install the OpenSSH client (openssh-clients, openssh-client)")
			}
			run := a.Exec
			if run == nil {
				run = func(path string, argv []string) error { return syscall.Exec(path, argv, os.Environ()) }
			}
			return run(path, argv)
		},
	}
	cmd.Flags().StringVarP(&user, "user", "l", "", "login name (default: the image's default user)")
	cmd.Flags().StringVarP(&identity, "identity", "i", "", "private key file to use")
	cmd.Flags().BoolVar(&strict, "strict", false, "check and remember the host key as ssh normally does")
	return cmd
}

// reachable reports whether an instance is up as far as asked: running and addressable, and with needSSH its ssh
// port accepting connections.
func reachable(i *vm.Info, needSSH bool) bool {
	if i.State != vm.StateRunning {
		return false
	}
	if i.Kind == instance.KindContainer || (i.Network == network.UserNetwork && !needSSH) {
		return true
	}
	host, port, ok := sshAddr(i)
	if !ok {
		return i.Network == network.UserNetwork || i.Network == "" // nothing more to wait for
	}
	if !needSSH {
		return true
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// waitUntilReachable polls until the instance is reachable, the timeout passes or ctx ends. It returns the last state seen.
func waitUntilReachable(ctx context.Context, c *client.Client, name string, needSSH bool, timeout time.Duration) (*vm.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last *vm.Info
	for {
		i, err := c.Get(ctx, name)
		if err != nil {
			if ctx.Err() != nil {
				return last, ctx.Err()
			}
			return last, err
		}
		last = i
		if reachable(i, needSSH) {
			return i, nil
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(waitEvery):
		}
	}
}

func (a *app) waitCmd() *cobra.Command {
	var timeout time.Duration
	var ssh bool
	cmd := &cobra.Command{
		Use:   "wait NAME",
		Short: "Wait until an instance is up",
		Long: "Block until the instance is running and has an address, then print it. With --ssh, until its ssh port\n" +
			"answers too. For scripts: bunk launch web1 ... && bunk wait --ssh web1 && bunk ssh web1 -- uptime\n" +
			"Exit status 1 when the time runs out.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeInstances(nil),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			t := u.Start(a.Stdout, "waiting for "+args[0])
			i, err := waitUntilReachable(cmd.Context(), c, args[0], ssh, timeout)
			if err != nil {
				t.Finish(u.Result(ui.Bad, args[0], "is not up"))
				if i != nil && i.State != vm.StateRunning {
					return withHint(fmt.Errorf("%s is %s", args[0], i.State), "start it: bunk start "+args[0])
				}
				return fmt.Errorf("%s was not up after %s: %w", args[0], timeout, err)
			}
			t.Finish(u.Result(ui.Good, args[0], "is up"+upAt(u, i)))
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "give up after this long")
	cmd.Flags().BoolVar(&ssh, "ssh", false, "wait for the ssh port to answer too")
	return cmd
}

// upAt is " at ADDRESS" for an instance that has one.
func upAt(u ui.UI, i *vm.Info) string {
	if i.IP != "" {
		return " at " + u.Cyan(i.IP)
	}
	return ""
}
