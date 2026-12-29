//go:build e2e

package e2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/htcosta/baryon/internal/cli"
)

// runByTheHost are commands no test types: the units and the agent's service run them, and the tests depend on them.
var runByTheHost = []string{
	"bn agent",                                        // baryon-agent.service in every --agent guest; every bn exec goes through it
	"bn daemon",                                       // baryon.service
	"bn netd", "bn netd --listen", "bn netd --policy", // baryon-netd.service, with their defaults
}

// testCoverage fails for every command and flag of bn that no test has run, so that a new one needs a test.
func testCoverage(t *testing.T) {
	root := cli.NewRoot(cli.Options{})
	used := map[string]bool{}
	for _, args := range invocations {
		markUsed(root, args, used)
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		var want []string
		if c.Runnable() {
			want = append(want, c.CommandPath())
		}
		flags := c.LocalNonPersistentFlags()
		if c == root {
			flags = c.PersistentFlags()
		}
		flags.VisitAll(func(f *pflag.Flag) {
			if f.Name != "help" {
				want = append(want, c.CommandPath()+" --"+f.Name)
			}
		})
		for _, w := range want {
			if !used[w] && !slices.Contains(runByTheHost, w) {
				t.Errorf("no test ran: %s", w)
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

// markUsed records the command and the flags of one bn command line.
func markUsed(root *cobra.Command, args []string, used map[string]bool) {
	c, _, err := root.Find(args)
	if err != nil {
		return
	}
	used[c.CommandPath()] = true
	positional := 0
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		a := args[i]
		var f *pflag.Flag
		switch {
		case strings.HasPrefix(a, "--"):
			name, _, _ := strings.Cut(a[2:], "=")
			if f = c.Flags().Lookup(name); f == nil {
				f = root.PersistentFlags().Lookup(name)
			}
		case len(a) > 1 && a[0] == '-':
			f = c.Flags().ShorthandLookup(a[1:2])
		default:
			// what follows "exec NAME" is the guest's command, not bn's flags
			if positional++; c.Name() == "exec" && positional == 2 {
				return
			}
		}
		if f == nil {
			continue
		}
		if root.PersistentFlags().Lookup(f.Name) != nil {
			used[root.CommandPath()+" --"+f.Name] = true
		} else {
			used[c.CommandPath()+" --"+f.Name] = true
		}
		if f.Value.Type() != "bool" && !strings.Contains(a, "=") {
			i++ // its value
		}
	}
}
