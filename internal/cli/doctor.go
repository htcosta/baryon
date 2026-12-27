package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/doctor"
	"github.com/htcosta/baryon/internal/netd"
	"github.com/htcosta/baryon/internal/ui"
)

func (a *app) doctorCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check what this host can and cannot run, and what to install",
		Long: "Check the host against the configuration: QEMU and qemu-img, KVM, UEFI firmware, vsock, /dev/net/tun, the\n" +
			"firewalls that would filter baryon's networks, Podman, SELinux, free disk and whether the daemon is\n" +
			"running. Nothing is changed (asking a daemon or helper whose socket systemd holds starts it). For the system\n" +
			"daemon, run it as root to see what the daemon sees. For your own daemon (user mode), run it as yourself: it\n" +
			"also checks the network helper, what the helper lets you use, and lingering. Exit status 1 means something\n" +
			"baryon cannot work without is missing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadClientConfig()
			if err != nil {
				return err
			}
			d := a.doctorDeps(cfg)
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

func userName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

// doctorDeps is the host as the checks of doctor and status see it: somebody who is not root and does not use the system
// daemon's socket is checking their own daemon.
func (a *app) doctorDeps(cfg *config.Config) doctor.Deps {
	d := doctor.SysDeps()
	if a.UserDirs != nil && cfg.Daemon.Socket != a.systemSocket() {
		d.User = userName()
		d.Helper = helperNetworks
	}
	return d
}

func helperNetworks(_ context.Context, socket string) ([]string, error) {
	c, err := netd.Dial(socket)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	infos, err := c.Networks()
	if err != nil {
		return nil, err
	}
	names := make([]string, len(infos))
	for i, n := range infos {
		names[i] = n.Name
	}
	return names, nil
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
