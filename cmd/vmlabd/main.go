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
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			if check {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "configuration is valid")
				return err
			}
			if squid {
				text, err := config.SquidConfig(cfg, runtime.GOOS)
				if err != nil {
					return err
				}
				_, err = fmt.Fprint(cmd.OutOrStdout(), text)
				return err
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
	if err := cmd.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlabd:", err)
		os.Exit(1)
	}
}
