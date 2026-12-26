package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/doctor"
	"github.com/htcosta/bunk/internal/ui"
)

func (a *app) doctorCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check what this host can and cannot run, and what to install",
		Long: "Check the host against the configuration: QEMU and qemu-img, KVM, UEFI firmware, vsock, /dev/net/tun, the\n" +
			"firewalls that would filter bunk's networks, a container engine, SELinux, free disk and whether the daemon is\n" +
			"running. Nothing is changed. Run it as root to see what the daemon sees. Exit status 1 means something bunk\n" +
			"cannot work without is missing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			d := doctor.SysDeps()
			d.Daemon = func(ctx context.Context, socket string) (string, error) {
				return client.New(socket).Version(ctx)
			}
			results := doctor.Run(cmd.Context(), cfg, d)
			if asJSON {
				enc := json.NewEncoder(a.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(results); err != nil {
					return err
				}
			} else {
				u := a.ui(a.Stdout)
				for _, r := range results {
					fmt.Fprintf(a.Stdout, "%s %-18s %s\n", levelWord(u, r.Level), r.Name, r.Detail)
					if r.Fix != "" {
						fmt.Fprintf(a.Stdout, "%-5s %-18s %s %s\n", "", "", u.Arrow(), u.Cyan(r.Fix))
					}
				}
			}
			if doctor.Failed(results) {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")
	return cmd
}

// levelWord is a check's level in a column five wide, coloured by what it means.
func levelWord(u ui.UI, l doctor.Level) string {
	w := fmt.Sprintf("%-5s", l)
	switch l {
	case doctor.OK:
		return u.Green(w)
	case doctor.Warn:
		return u.Yellow(w)
	case doctor.Fail:
		return u.Red(w)
	}
	return u.Dim(w)
}
