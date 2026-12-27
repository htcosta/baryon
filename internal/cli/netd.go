package cli

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/activation"
	"github.com/htcosta/baryon/internal/firewall"
	"github.com/htcosta/baryon/internal/netd"
)

func (a *app) netdCmd() *cobra.Command {
	var policyFile, socket string
	cmd := &cobra.Command{
		Use:   "netd",
		Short: "Run the network helper for the daemons of users (root)",
		Long: "Run the helper that does, for the users a root-owned policy file names, what a daemon that is not root cannot: the\n" +
			"bridges and NAT of their networks, a tap for a VM, a container on a network, the DHCP and DNS sockets. It makes the networks of\n" +
			"the policy when it starts, listens on a socket anybody may connect to, and does only the few requests of docs/user-mode.md for\n" +
			"the user the kernel says is at the other end. It is run by systemd, as root, from baryon-netd.socket: the first\n" +
			"connection starts it. It does not exit when idle, because it is what keeps the firewall open for the bridges.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Geteuid() != 0 {
				return errors.New("the network helper runs as root")
			}
			l, err := activation.Listener(socket) // before the firewall tools are run, which must not inherit it
			if err != nil {
				return err
			}
			policy, err := netd.LoadPolicy(policyFile)
			if err != nil {
				return err
			}
			logger := log.New(a.Stderr, "baryon-netd: ", log.LstdFlags)
			srv := &netd.Server{Policy: policy, Sys: netd.SysSystem{}, Logf: logger.Printf}
			srv.Setup()
			if policy.Firewall != "off" {
				fwCtx, stop := context.WithCancel(cmd.Context())
				defer stop()
				go (&firewall.Firewall{Logf: logger.Printf}).Keep(fwCtx, srv.Bridges, 30*time.Second)
			}
			if l == nil {
				if l, err = netd.Listen(socket); err != nil {
					return err
				}
				defer os.Remove(socket)
			}
			logger.Printf("version %s listening on %s (%d networks, policy %s)", a.Version, socket, len(policy.Networks), policyFile)
			return srv.Serve(cmd.Context(), l)
		},
	}
	cmd.Flags().StringVar(&policyFile, "policy", netd.DefaultPolicyPath, "the file that says which user may use which network")
	cmd.Flags().StringVar(&socket, "listen", netd.DefaultSocket, "the socket to listen on")
	return cmd
}
