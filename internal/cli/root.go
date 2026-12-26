// Package cli implements the bunk command line.
package cli

import (
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	"github.com/htcosta/bunk/internal/config"
	"github.com/htcosta/bunk/internal/ui"
)

// DefaultConfigPath is read when --config is not given and the file exists.
const DefaultConfigPath = "/etc/bunk/config.yaml"

// Options carries what the commands need from their environment, so tests can replace it.
type Options struct {
	Version string
	// Build says how the binary was built, for `bunk version --long`. The zero value prints only what is known.
	Build  BuildInfo
	HTTP   *http.Client // nil: image.NewHTTPClient()
	Stdin  io.Reader    // nil: os.Stdin
	Stdout io.Writer
	Stderr io.Writer
	// Terminal makes the commands behave as if stdin and stdout were a terminal (progress, prompts, glyphs), for
	// tests that cannot have one.
	Terminal bool
	// Exec replaces this process with a program (bunk ssh). Nil: syscall.Exec. Tests replace it.
	Exec func(path string, argv []string) error
	// SSHPath is the ssh program for bunk ssh. Empty: the one on the PATH.
	SSHPath string
}

type app struct {
	Options
	configFile string
	storage    string
	socket     string
	color      string
}

// ui is how output to w is dressed: colour and glyphs on a terminal, plain text anywhere else.
func (a *app) ui(w io.Writer) ui.UI {
	u := ui.New(w, a.color, nil)
	if a.Terminal {
		u.Rich, u.Unicode = true, true
	}
	return u
}

// interactive reports whether there is a person to ask or to show progress to.
func (a *app) interactive() bool {
	return a.Terminal || (isTerminal(a.Stdin) && isTerminal(a.Stdout))
}

// NewRoot builds the bunk command tree.
func NewRoot(o Options) *cobra.Command {
	root, _ := build(o)
	return root
}

func build(o Options) (*cobra.Command, *app) {
	if o.Stdin == nil {
		o.Stdin = os.Stdin
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	a := &app{Options: o}

	root := &cobra.Command{
		Use:           "bunk",
		Short:         "Manage VMs, microVMs and containers on this host",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(o.Stdout)
	root.SetErr(o.Stderr)
	root.PersistentFlags().StringVar(&a.configFile, "config", "", "config file (default "+DefaultConfigPath+" if it exists, else built-in defaults)")
	root.PersistentFlags().StringVar(&a.storage, "storage", "", "override storage.path from the config")
	root.PersistentFlags().StringVar(&a.socket, "socket", "", "override daemon.socket from the config")
	root.PersistentFlags().StringVar(&a.color, "color", "auto", "colour the output: auto (on a terminal), always or never; NO_COLOR is honoured")

	root.AddCommand(a.versionCmd(), a.doctorCmd(), a.topCmd(), a.setCmd(), a.diskCmd(), a.nicCmd(), a.snapshotCmd(), a.configCmd(), a.imageCmd(), a.daemonCmd(),
		a.launchCmd(), a.consoleCmd(), a.isoCmd(), a.logsCmd(), a.execCmd(), a.clipboardCmd(), a.agentCmd(), a.applyCmd(), a.exportCmd(), a.networkCmd(), a.listCmd(), a.infoCmd(), a.startCmd(), a.stopCmd(), a.deleteCmd(), a.eventsCmd(),
		a.sshCmd(), a.waitCmd(), a.statusCmd(), a.examplesCmd())
	a.groupCommands(root)
	return root, a
}

// loadConfig applies the --config / --storage precedence: flag, then the default file, then built-ins.
func (a *app) loadConfig() (*config.Config, error) {
	file := a.configFile
	if file == "" {
		if _, err := os.Stat(DefaultConfigPath); err == nil {
			file = DefaultConfigPath
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	cfg, err := config.Load(file)
	if err != nil {
		return nil, err
	}
	if a.storage != "" {
		cfg.Storage.Path = a.storage
	}
	if a.socket != "" {
		cfg.Daemon.Socket = a.socket
	}
	if a.storage != "" || a.socket != "" {
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}
