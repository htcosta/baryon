package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
)

func (a *app) isoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "iso",
		Short: "Put an ISO in a VM's CD-ROM drive, or take it out",
		Long: "Every VM has a CD-ROM drive. 'iso attach' puts an ISO in it, in a running VM at once and in every\n" +
			"later start; the VM still boots from its disk. 'iso eject' takes it out again: the install ISO of\n" +
			"a launch --iso too, which is otherwise ejected by itself when the installer first resets the guest.\n" +
			"MicroVMs and containers have no drive.",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "attach NAME ISO",
		Short: "Put an ISO file (on this host) in the drive",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			// The daemon runs elsewhere: a path must not depend on this process's directory.
			path, err := filepath.Abs(args[1])
			if err != nil {
				return err
			}
			if _, err := c.AttachISO(cmd.Context(), args[0], path); err != nil {
				return err
			}
			fmt.Fprintf(a.Stdout, "%s: ISO attached (%s)\n", args[0], path)
			return nil
		},
	}, &cobra.Command{
		Use:   "eject NAME",
		Short: "Take the ISO out of the drive",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if _, err := c.EjectISO(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Fprintf(a.Stdout, "%s: ISO ejected\n", args[0])
			return nil
		},
	})
	return cmd
}
