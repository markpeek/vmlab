package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"vmlab/internal/console"
	"vmlab/internal/detach"

	"github.com/spf13/cobra"
)

func main() {
	args, detached, err := detach.Main(os.Args[1:])
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-console:", err)
		os.Exit(1)
	}
	if detached {
		return
	}
	var device, serial, socket, logPath string
	cmd := &cobra.Command{
		Use:           "vmlab-console",
		Version:       "0.1.0",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (device == "") == (serial == "") {
				return fmt.Errorf("exactly one of --device or --serial-socket is required")
			}
			if serial != "" {
				return console.RunSerialSocket(cmd.Context(), serial, socket, logPath)
			}
			return console.Run(cmd.Context(), device, socket, logPath)
		},
	}
	cmd.SetArgs(args)
	cmd.Flags().StringVar(&device, "device", "", "nmdm B device (bhyve)")
	cmd.Flags().StringVar(&serial, "serial-socket", "", "Socket the QEMU serial port connects to")
	cmd.Flags().StringVar(&socket, "socket", "", "Interactive socket")
	cmd.Flags().StringVar(&logPath, "log", "", "Append-only serial log")
	for _, name := range []string{"socket", "log"} {
		_ = cmd.MarkFlagRequired(name)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := cmd.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-console:", err)
		os.Exit(1)
	}
}
