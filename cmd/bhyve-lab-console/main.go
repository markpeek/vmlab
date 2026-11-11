package main

import (
	"bhyve-automation-go/internal/console"
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

func main() {
	var device, socket, logPath string
	cmd := &cobra.Command{Use: "bhyve-lab-console", Version: "0.1.0", SilenceUsage: true, SilenceErrors: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return console.Run(cmd.Context(), device, socket, logPath) }}
	cmd.Flags().StringVar(&device, "device", "", "nmdm B device")
	cmd.Flags().StringVar(&socket, "socket", "", "Interactive socket")
	cmd.Flags().StringVar(&logPath, "log", "", "Append-only serial log")
	for _, name := range []string{"device", "socket", "log"} {
		_ = cmd.MarkFlagRequired(name)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if e := cmd.ExecuteContext(ctx); e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "bhyve-lab-console:", e)
		os.Exit(1)
	}
}
