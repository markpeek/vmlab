package main

import (
	"bhyve-automation-go/internal/client"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if e := client.Command().ExecuteContext(ctx); e != nil {
		var exit *client.ExitError
		if errors.As(e, &exit) {
			os.Exit(exit.Code)
		}
		_, _ = fmt.Fprintln(os.Stderr, "bhyve-lab:", e)
		os.Exit(1)
	}
}
