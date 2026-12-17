// Command downbeat reports jobs to Downbeat (https://downbeat.sh), manages
// checks, and serves Downbeat to AI agents over MCP.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/downbeat-hq/cli/internal/cli"
)

func main() {
	// Only "mcp" stops on a signal through the context; "run" handles
	// signals itself and passes them on to the job.
	ctx := context.Background()
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	code := cli.Main(ctx, os.Args[1:], cli.OSEnv())
	os.Exit(code)
}
