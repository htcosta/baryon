package cli

import (
	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/vm"
)

// completeInstances completes instance names for a shell, from the daemon: those keep(i) accepts (all when nil),
// and not the ones already on the command line. A daemon that does not answer completes nothing.
func (a *app) completeInstances(keep func(*vm.Info) bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		c, err := a.client()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		all, err := c.List(cmd.Context())
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		given := map[string]bool{}
		for _, g := range args {
			given[g] = true
		}
		var names []string
		for _, i := range all {
			if !given[i.Name] && (keep == nil || keep(i)) {
				names = append(names, i.Name)
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
}

// completeFirst is completeInstances for a command that takes one name and then something else: it completes only
// the first argument.
func (a *app) completeFirst(keep func(*vm.Info) bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	f := a.completeInstances(keep)
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return f(cmd, args, toComplete)
	}
}
