package cli

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"
)

// BuildInfo describes how the binary was built. Every field may be empty.
type BuildInfo struct {
	Commit   string // VCS revision
	Time     string // VCS commit time, RFC 3339
	Modified bool   // the tree had uncommitted changes
	Go       string // toolchain, such as go1.27.5
	Platform string // GOOS/GOARCH
}

// BuildInfoFromRuntime reads what the Go toolchain embedded in the running binary (the VCS settings of `go build`).
func BuildInfoFromRuntime() BuildInfo {
	b := BuildInfo{Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return b
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			b.Commit = s.Value
		case "vcs.time":
			b.Time = s.Value
		case "vcs.modified":
			b.Modified = s.Value == "true"
		}
	}
	return b
}

// long renders the lines of `bn version --long`: the version, then only the facts that are known.
func (b BuildInfo) long(version string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "baryon %s\n", version)
	if b.Commit != "" {
		c := b.Commit
		if len(c) > 12 {
			c = c[:12]
		}
		if b.Modified {
			c += " (modified)"
		}
		fmt.Fprintf(&sb, "commit   %s\n", c)
	}
	if b.Time != "" {
		fmt.Fprintf(&sb, "built    %s\n", b.Time)
	}
	if b.Go != "" || b.Platform != "" {
		fmt.Fprintf(&sb, "go       %s\n", strings.TrimSpace(b.Go+" "+b.Platform))
	}
	return sb.String()
}

func (a *app) versionCmd() *cobra.Command {
	var long bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the baryon version",
		Long:  "Print the baryon version on one line, which scripts can rely on. --long adds the commit, the build time and the toolchain.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if long {
				_, err := fmt.Fprint(a.Stdout, a.Build.long(a.Version))
				return err
			}
			_, err := fmt.Fprintln(a.Stdout, a.Version)
			return err
		},
	}
	cmd.Flags().BoolVar(&long, "long", false, "also print the commit, the build time and the Go toolchain")
	return cmd
}
