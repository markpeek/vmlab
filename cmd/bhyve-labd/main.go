package main

import (
	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/daemon"
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

func main() {
	var path string
	var check bool
	cmd := &cobra.Command{Use: "bhyve-labd", Version: "0.1.0", SilenceUsage: true, SilenceErrors: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, e := config.Load(path)
		if e != nil {
			return e
		}
		if check {
			_, e = fmt.Fprintln(cmd.OutOrStdout(), "configuration is valid")
			return e
		}
		return daemon.Run(cmd.Context(), cfg)
	}}
	cmd.Flags().StringVar(&path, "config", "/usr/local/etc/bhyve-lab.toml", "Configuration file")
	cmd.Flags().BoolVar(&check, "check", false, "Validate configuration and exit")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if e := cmd.ExecuteContext(ctx); e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "bhyve-labd:", e)
		os.Exit(1)
	}
}
