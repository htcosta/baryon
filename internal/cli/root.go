// Package cli implements the baryon command line.
package cli

import (
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/ui"
)

// DefaultConfigPath is read when --config is not given and the file exists.
const DefaultConfigPath = "/etc/baryon/config.yaml"

// systemConfigPath is where a user's baryon looks for the system daemon's socket; a variable for the tests.
var systemConfigPath = DefaultConfigPath

// Options carries what the commands need from their environment, so tests can replace it.
type Options struct {
	Version string
	// Build says how the binary was built, for `bn version --long`. The zero value prints only what is known.
	Build  BuildInfo
	HTTP   *http.Client // nil: image.NewHTTPClient()
	Stdin  io.Reader    // nil: os.Stdin
	Stdout io.Writer
	Stderr io.Writer
	// Terminal makes the commands behave as if stdin and stdout were a terminal (progress, prompts, glyphs), for
	// tests that cannot have one.
	Terminal bool
	// Exec replaces this process with a program (bn ssh). Nil: syscall.Exec. Tests replace it.
	Exec func(path string, argv []string) error
	// SSHPath is the ssh program for bn ssh. Empty: the one on the PATH.
	SSHPath string
	// UserDirs is set when baryon runs as a user and not as root: its daemon, and the client that talks to it, then live in the
	// user's own directories (docs/user-mode.md). Nil: the system ones (/etc/baryon, /var/lib/baryon, /run/baryon).
	UserDirs *config.UserDirs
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

// NewRoot builds the baryon command tree.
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
		Use:           "bn",
		Short:         "Manage VMs, microVMs and containers on this host",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(o.Stdout)
	root.SetErr(o.Stderr)
	root.PersistentFlags().StringVar(&a.configFile, "config", "", "config file (default ~/.config/baryon/config.yaml as a user, "+DefaultConfigPath+" as root, if it exists, else built-in defaults)")
	root.PersistentFlags().StringVar(&a.storage, "storage", "", "override storage.path from the config")
	root.PersistentFlags().StringVar(&a.socket, "socket", "", "override daemon.socket from the config")
	root.PersistentFlags().StringVar(&a.color, "color", "auto", "colour the output: auto (on a terminal), always or never; NO_COLOR is honoured")

	root.AddCommand(a.versionCmd(), a.doctorCmd(), a.topCmd(), a.setCmd(), a.diskCmd(), a.nicCmd(), a.snapshotCmd(), a.configCmd(), a.imageCmd(), a.daemonCmd(), a.netdCmd(),
		a.launchCmd(), a.consoleCmd(), a.isoCmd(), a.logsCmd(), a.execCmd(), a.clipboardCmd(), a.agentCmd(), a.applyCmd(), a.exportCmd(), a.networkCmd(), a.listCmd(), a.infoCmd(), a.startCmd(), a.stopCmd(), a.deleteCmd(), a.eventsCmd(),
		a.sshCmd(), a.waitCmd(), a.statusCmd(), a.examplesCmd())
	a.groupCommands(root)
	return root, a
}

// loadConfig applies the --config / --storage precedence: flag, then the default file, then built-ins.
func (a *app) loadConfig() (*config.Config, error) {
	file := a.configFile
	if file == "" {
		// A user's own baryon reads the user's file and never the system's: that one is for a daemon that is root's, with its group
		// and /var/lib/baryon.
		own := DefaultConfigPath
		if a.UserDirs != nil {
			own = a.UserDirs.ConfigFile()
		}
		if _, err := os.Stat(own); err == nil {
			file = own
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	cfg, err := config.LoadFor(file, a.UserDirs)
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

// loadClientConfig is loadConfig for a command that talks to a daemon. A user's baryon looks for the daemon in this order: the socket of
// its own daemon, if there is one; then the system daemon's, for somebody in its group; and otherwise its own, so that the message
// about a daemon that is not running names the socket to start it on. An explicit --socket, or a daemon.socket in the user's file,
// is taken as it is.
func (a *app) loadClientConfig() (*config.Config, error) {
	cfg, err := a.loadConfig()
	if err != nil || a.UserDirs == nil || a.socket != "" || cfg.Daemon.Socket != a.UserDirs.Socket() {
		return cfg, err
	}
	if exists(cfg.Daemon.Socket) {
		return cfg, nil
	}
	if sys := a.systemSocket(); exists(sys) {
		cfg.Daemon.Socket = sys
	}
	return cfg, nil
}

// systemSocket is where the system daemon listens: the default, or what /etc/baryon/config.yaml says if it says.
func (a *app) systemSocket() string {
	if sys, err := config.Load(systemConfigPath); err == nil {
		return sys.Daemon.Socket
	}
	return config.Default().Daemon.Socket
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
