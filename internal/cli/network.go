package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/network"
)

func (a *app) networkCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "network", Short: "Show the networks instances can join"}
	cmd.AddCommand(a.networkListCmd())
	return cmd
}

func (a *app) networkListCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List networks and whether they are up",
		Long: "List the networks from the configuration. A network that is down shows why: usually the daemon\n" +
			"lacks the privileges to manage bridges (CAP_NET_ADMIN), or a port such as DNS is taken.\n" +
			`The built-in "user" network always exists and is not listed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			all, err := c.Networks(cmd.Context())
			if err != nil {
				return err
			}
			if all == nil {
				all = []network.Status{}
			}
			switch output {
			case "table":
				u := a.ui(a.Stdout)
				var rows [][]string
				for _, n := range all {
					state := u.Green("up")
					if !n.Up {
						state = u.Red("down: " + n.Error)
					}
					rows = append(rows, []string{u.Cyan(n.Name), n.Mode, n.Bridge, dash(n.Subnet), dash(n.Gateway), dash(n.Domain), state, fmt.Sprint(len(n.Leases))})
				}
				return u.Table(a.Stdout, []string{"NAME", "MODE", "BRIDGE", "SUBNET", "GATEWAY", "DOMAIN", "STATE", "INSTANCES"}, rows)
			case "json":
				return a.printJSON(all)
			case "yaml":
				return a.printYAML(all)
			}
			return fmt.Errorf("unknown output format %q (use table, json or yaml)", output)
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table, json or yaml")
	return cmd
}
