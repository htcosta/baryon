// Command bunk manages VMs, microVMs and containers on a single host.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/htcosta/bunk/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(ctx, cli.Options{Version: version, Build: cli.BuildInfoFromRuntime()})
	stop()
	os.Exit(code)
}
