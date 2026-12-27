package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/doctor"
	"github.com/htcosta/baryon/internal/vm"
)

func (a *app) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "One-screen summary of the daemon, instances and networks",
		Long: "The daemon and its version, how many instances are running, which networks are up and, from the same checks\n" +
			"as bn doctor, what is wrong with this host (nothing is listed when all is well).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadClientConfig()
			if err != nil {
				return err
			}
			c := client.New(cfg.Daemon.Socket)
			u := a.ui(a.Stdout)
			out := a.Stdout
			label := func(s string) string { return u.Dim(fmt.Sprintf("%-10s", s)) }

			version, err := c.Version(cmd.Context())
			if err != nil {
				fmt.Fprintf(out, "%s%s\n", label("Daemon"), u.Red("not running")+u.Dim("  ("+cfg.Daemon.Socket+")"))
				return err
			}
			fmt.Fprintf(out, "%s%s  %s\n", label("Daemon"), u.State("running"), u.Dim("baryon "+version+" · "+cfg.Daemon.Socket))

			all, err := c.List(cmd.Context())
			if err != nil {
				return err
			}
			counts := map[vm.State]int{}
			for _, i := range all {
				counts[i.State]++
			}
			var parts []string
			if n := counts[vm.StateRunning]; n > 0 {
				parts = append(parts, u.Green(fmt.Sprintf("%d running", n)))
			}
			if n := counts[vm.StateStopped]; n > 0 {
				parts = append(parts, u.Yellow(fmt.Sprintf("%d stopped", n)))
			}
			if n := len(all) - counts[vm.StateRunning] - counts[vm.StateStopped]; n > 0 {
				parts = append(parts, u.Red(fmt.Sprintf("%d unknown", n)))
			}
			if len(parts) == 0 {
				parts = append(parts, u.Dim("none yet: bn launch NAME --image debian-13"))
			}
			fmt.Fprintf(out, "%s%s\n", label("Instances"), strings.Join(parts, u.Dim(" · ")))

			nets, err := c.Networks(cmd.Context())
			if err != nil {
				return err
			}
			for k, n := range nets {
				l := ""
				if k == 0 {
					l = "Networks"
				}
				state := u.Green("up")
				detail := n.Subnet
				if !n.Up {
					state, detail = u.Red("down"), n.Error
				}
				if n.Up && len(n.Leases) > 0 {
					detail += fmt.Sprintf(" · %d in use", len(n.Leases))
				}
				fmt.Fprintf(out, "%s%s %s  %s\n", label(l), u.Cyan(n.Name), state, u.Dim(detail))
			}

			d := a.doctorDeps(cfg)
			d.Daemon = func(ctx context.Context, socket string) (string, error) { return version, nil }
			var bad []string
			var worst doctor.Level = doctor.OK
			for _, r := range doctor.Run(cmd.Context(), cfg, d) {
				switch r.Level {
				case doctor.Fail:
					bad, worst = append(bad, r.Name), doctor.Fail
				case doctor.Warn:
					bad = append(bad, r.Name)
					if worst != doctor.Fail {
						worst = doctor.Warn
					}
				}
			}
			switch {
			case len(bad) == 0:
				fmt.Fprintf(out, "%s%s\n", label("Host"), u.Green("all checks pass"))
			case worst == doctor.Fail:
				fmt.Fprintf(out, "%s%s  %s\n", label("Host"), u.Red(strings.Join(bad, ", ")), u.Dim("bn doctor says what to do"))
			default:
				fmt.Fprintf(out, "%s%s  %s\n", label("Host"), u.Yellow(strings.Join(bad, ", ")), u.Dim("bn doctor says what to do"))
			}
			return nil
		},
	}
}
