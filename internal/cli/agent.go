package cli

import (
	"context"
	"fmt"
	"net"

	"github.com/spf13/cobra"

	"github.com/htcosta/bunk/internal/agent"
)

// agentListen opens the agent's vsock listener; tests replace it, as vsock needs a guest.
var agentListen = agent.Listen

func (a *app) agentCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "agent",
		Short: "Run the guest agent (inside a guest, not on the host)",
		Long: "Run the guest agent: it listens on virtio-vsock and runs the commands that 'bunk exec' on the\n" +
			"host asks for. It belongs inside the guest, normally as a service that bunk installs through\n" +
			"cloud-init when the instance is created with --agent. It runs commands as the user it runs as\n" +
			"(root, as a service) and only accepts connections from the host.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			l, err := agentListen()
			if err != nil {
				return fmt.Errorf("listen on vsock: %w (this is meant to run inside a guest started with a vsock device; "+
					"a guest kernel needs vsock support, e.g. the vmw_vsock_virtio_transport module)", err)
			}
			return a.serveAgent(cmd.Context(), l)
		},
	}
}

func (a *app) serveAgent(ctx context.Context, l net.Listener) error {
	srv := &agent.Server{
		Allow: agent.FromHostPeer,
		Logf:  func(f string, args ...any) { fmt.Fprintf(a.Stderr, "bunk agent: "+f+"\n", args...) },
	}
	go func() { <-ctx.Done(); l.Close() }()
	fmt.Fprintf(a.Stderr, "bunk agent: listening for the host (protocol %d)\n", agent.Version)
	return srv.Serve(l)
}
