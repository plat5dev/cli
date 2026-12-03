package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/plat5dev/cli/internal/cmd"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := cmd.ExecuteContext(ctx); err != nil {
		os.Exit(cmd.ExitCode(err))
	}
}
