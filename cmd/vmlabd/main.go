package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"text/tabwriter"

	"vmlab/internal/config"
	"vmlab/internal/controller"
	"vmlab/internal/daemon"
	"vmlab/internal/upgrade"

	"github.com/spf13/cobra"
)

func main() {
	var path, example, output string
	var check, commentDefaults, merge, squid bool
	cmd := &cobra.Command{
		Use:           "vmlabd",
		Version:       "0.1.0",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, flag := range []string{"comment-defaults", "example", "output"} {
				if cmd.Flags().Changed(flag) && !merge {
					return fmt.Errorf("--%s goes with --merge-config", flag)
				}
			}
			cfg, err := config.Load(path)
			if err != nil {
				return err
			}
			if check {
				return checkUpgrade(cmd.OutOrStdout(), cfg)
			}
			if merge {
				return mergeConfig(cmd.OutOrStdout(), path, example, output, commentDefaults)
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
	cmd.Flags().BoolVar(&check, "check", false, "Validate the configuration, report what restarting vmlabd changes, and exit")
	cmd.Flags().BoolVar(&squid, "print-squid-config", false, "Print a squid configuration for guest package access and exit")
	cmd.Flags().BoolVar(&merge, "merge-config", false, "Print the configuration merged into this release's example and exit")
	cmd.Flags().StringVar(&example, "example", "", "The example --merge-config merges into (default: the configuration file's name with .example)")
	cmd.Flags().BoolVar(&commentDefaults, "comment-defaults", false, "Comment out --merge-config's lines that set a default, so they follow later releases' defaults")
	cmd.Flags().StringVar(&output, "output", "-", "The file --merge-config creates, readable only by its owner, or - for standard output")
	cmd.MarkFlagsMutuallyExclusive("check", "merge-config", "print-squid-config")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := cmd.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlabd:", err)
		os.Exit(1)
	}
}

// mergeConfig writes the configuration file at path merged into example,
// a release's vmlab.toml.example, for the administrator to compare with
// diff and install: the release's descriptions of every setting, with this
// host's values. It writes to w when output is "-", and otherwise creates
// output with mode 0600, since vmlab.toml is closed to other users; a
// redirection would create it with the shell's umask instead. An existing
// output is refused, so a file or link another user left in /tmp can't
// receive it. commentDefaults comments out the lines that set defaults.
func mergeConfig(w io.Writer, path, example, output string, commentDefaults bool) error {
	if example == "" {
		example = path + ".example"
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text, err := os.ReadFile(example)
	if err != nil {
		return err
	}
	merged, err := upgrade.MergeExample(text, current, commentDefaults)
	if err != nil {
		return err
	}
	if output == "-" {
		_, err = w.Write(merged)
		return err
	}
	f, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s exists; remove it or name another --output", output)
	}
	if err != nil {
		return err
	}
	if _, err = f.Write(merged); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// checkUpgrade reports, for a valid configuration, what starting this
// vmlabd changes compared with the one running: run after installing a new
// release, before restarting the service. The findings are warnings, so
// the exit status stays 0.
func checkUpgrade(w io.Writer, cfg config.Config) error {
	if _, err := fmt.Fprintln(w, "configuration is valid"); err != nil {
		return err
	}
	c, err := controller.Inspect(cfg)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	if _, err = fmt.Fprintln(tw, "CHECK\tSTATUS\tDETAIL"); err != nil {
		return err
	}
	for _, check := range c.UpgradeReport() {
		status := "PASS"
		switch {
		case !check.OK:
			status = "FAIL"
		case check.Warn:
			status = "WARN"
		}
		if _, err = fmt.Fprintf(tw, "%s\t%s\t%s\n", check.Name, status, check.Detail); err != nil {
			return err
		}
	}
	return tw.Flush()
}
