package cli

import (
	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/ui"
)

func (a *app) logsCmd() *cobra.Command {
	var follow bool
	var tail int
	cmd := &cobra.Command{
		Use:   "logs [flags] NAME",
		Short: "Show the output of a container, or the serial console log of a VM",
		Long: "Show what a container wrote to its standard output and error (stdout to stdout, stderr to stderr), or what a\n" +
			"VM printed on its serial console: boot messages, kernel panics, whatever the guest says there. A VM's log is\n" +
			"kept across stops, crashes and daemon restarts (the last few MiB), so it can be read after the fact. With -f it\n" +
			"keeps following until the instance stops or you press Ctrl-C.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			// What a guest printed is shown to a person on a terminal: without the sequences that do more than colour the text.
			stdout, stderr := a.Stdout, a.Stderr
			if a.Terminal || isTerminal(stdout) {
				stdout = ui.SafeTerminal(stdout)
			}
			if a.Terminal || isTerminal(stderr) {
				stderr = ui.SafeTerminal(stderr)
			}
			return c.Logs(cmd.Context(), args[0], follow, tail, stdout, stderr)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep following the output")
	cmd.Flags().IntVar(&tail, "tail", -1, "show only the last N lines (default: all)")
	return cmd
}
