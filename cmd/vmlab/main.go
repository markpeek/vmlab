package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"vmlab/internal/client"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if e := client.Command().ExecuteContext(ctx); e != nil {
		var exit *client.ExitError
		if errors.As(e, &exit) {
			os.Exit(exit.Code)
		}
		_, _ = fmt.Fprintln(os.Stderr, "vmlab:", e)
		os.Exit(1)
	}
}
