package main

import (
	"flag"
	"fmt"
	"os"

	"vmlab/internal/detach"
	"vmlab/internal/supervisor"
)

func main() {
	args, detached, e := detach.Main(os.Args[1:])
	if e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise:", e)
		os.Exit(125)
	}
	if detached {
		return
	}
	flags := flag.NewFlagSet("vmlab-supervise", flag.ExitOnError)
	status := flags.String("status", "", "Durable exit record path")
	events := flags.String("qmp-events", "", "QEMU QMP socket for exit reasons")
	reboots := flags.Int("reboots", 0, "Guest reboots that continue the VM")
	_ = flags.Parse(args)
	if *status == "" {
		_, _ = fmt.Fprintln(os.Stderr, "--status is required")
		os.Exit(125)
	}
	code, e := supervisor.Run(supervisor.Options{Status: *status, QMPEvents: *events, Reboots: *reboots, Command: flags.Args()})
	if e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise:", e)
	}
	os.Exit(code)
}
