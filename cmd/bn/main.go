// Command baryon manages VMs, microVMs and containers on a single host.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/htcosta/baryon/internal/cli"
	"github.com/htcosta/baryon/internal/config"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	o := cli.Options{Version: version, Build: cli.BuildInfoFromRuntime()}
	if os.Geteuid() != 0 { // a user's baryon lives in the user's own directories (docs/user-mode.md)
		home, _ := os.UserHomeDir()
		if d, err := config.UserDirsFor(os.Getenv, os.Geteuid(), home); err == nil {
			o.UserDirs = &d
		}
	}
	code := cli.Main(ctx, o)
	stop()
	os.Exit(code)
}
