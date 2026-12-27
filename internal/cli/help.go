package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// The groups the top-level help shows, in order, and what is in each. A command that is in none (agent, netd) is
// hidden: it is for guests and scripts, not for someone reading the help.
var helpGroups = []struct {
	id, title string
	commands  []string
}{
	{"everyday", "Everyday", []string{"launch", "list", "info", "ssh", "exec", "clipboard", "console", "start", "stop", "delete", "logs", "top", "wait"}},
	{"change", "Change", []string{"set", "disk", "nic", "snapshot", "iso", "apply", "export"}},
	{"host", "Host", []string{"status", "image", "network", "events", "doctor", "daemon", "config", "version", "examples"}},
}

// groupCommands files every command under its group, hides the ones that are not for people, and replaces the root's
// help with a grouped, coloured one. Help for a command is cobra's own.
func (a *app) groupCommands(root *cobra.Command) {
	for _, g := range helpGroups {
		root.AddGroup(&cobra.Group{ID: g.id, Title: g.title})
		for _, name := range g.commands {
			if c, _, err := root.Find([]string{name}); err == nil && c != root {
				c.GroupID = g.id
			}
		}
	}
	root.SetHelpCommandGroupID("host")
	root.SetCompletionCommandGroupID("host")
	root.CompletionOptions.HiddenDefaultCmd = true
	for _, name := range []string{"agent", "netd"} { // for guests and for systemd
		if c, _, err := root.Find([]string{name}); err == nil {
			c.Hidden = true
		}
	}

	def := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd != root {
			def(cmd, args)
			return
		}
		fmt.Fprint(a.Stdout, a.rootHelp(root))
	})
}

func (a *app) rootHelp(root *cobra.Command) string {
	u := a.ui(a.Stdout)
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n\n", u.Bold("bunk"), root.Short)
	for _, g := range helpGroups {
		fmt.Fprintf(&b, "%s\n", u.Bold(g.title))
		for _, name := range g.commands {
			c, _, err := root.Find([]string{name})
			if err != nil || c == root || c.Hidden {
				continue
			}
			fmt.Fprintf(&b, "  %s%s\n", u.Cyan(c.Name()), strings.Repeat(" ", max(1, 10-len(c.Name())))+c.Short)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "%s\n", u.Bold("Flags"))
	for _, line := range strings.Split(strings.TrimRight(root.LocalFlags().FlagUsages(), "\n"), "\n") {
		fmt.Fprintf(&b, "%s\n", line)
	}
	fmt.Fprintf(&b, "\n%s\n", u.Dim("bunk COMMAND --help for details; bunk examples for recipes."))
	return b.String()
}
