package cli

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/config"
)

func (a *app) configCmd() *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "Inspect and validate the configuration"}

	var defaults bool
	show := &cobra.Command{
		Use:   "show",
		Short: "Print the effective configuration (or the shipped defaults with --defaults)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if defaults {
				_, err := a.Stdout.Write(config.DefaultYAML())
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			out, err := yaml.Marshal(cfg)
			if err != nil {
				return err
			}
			_, err = a.Stdout.Write(out)
			return err
		},
	}
	show.Flags().BoolVar(&defaults, "defaults", false, "print the commented default config file, suitable for /etc/baryon/config.yaml")

	validate := &cobra.Command{
		Use:   "validate",
		Short: "Check the configuration and report every problem",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := a.loadConfig(); err != nil {
				return err
			}
			_, err := fmt.Fprintln(a.Stdout, "configuration is valid")
			return err
		},
	}

	c.AddCommand(show, validate)
	return c
}
