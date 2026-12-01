package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"vmlab/internal/config"
	"vmlab/internal/daemon"

	"github.com/spf13/cobra"
)

func main() {
	var path string
	var check, squid bool
	cmd := &cobra.Command{
		Use:           "vmlabd",
		Version:       "0.1.0",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, e := config.Load(path)
			if e != nil {
				return e
			}
			if check {
				_, e = fmt.Fprintln(cmd.OutOrStdout(), "configuration is valid")
				return e
			}
			if squid {
				text, e := config.SquidConfig(cfg, runtime.GOOS)
				if e != nil {
					return e
				}
				_, e = fmt.Fprint(cmd.OutOrStdout(), text)
				return e
			}
			return daemon.Run(cmd.Context(), cfg)
		},
	}
	cmd.Flags().StringVar(&path, "config", "/usr/local/etc/vmlab.toml", "Configuration file")
	cmd.Flags().BoolVar(&check, "check", false, "Validate configuration and exit")
	cmd.Flags().BoolVar(&squid, "print-squid-config", false, "Print a squid configuration for guest package access and exit")
	cmd.MarkFlagsMutuallyExclusive("check", "print-squid-config")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if e := cmd.ExecuteContext(ctx); e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlabd:", e)
		os.Exit(1)
	}
}
