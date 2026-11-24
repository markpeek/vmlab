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
	reboots := flags.Int("reboots", 0, "Marked guest reboots that continue the VM")
	rebootDisk := flags.String("reboot-disk", "", "Disk whose first sector marks a provisioning reboot")
	var tpm supervisor.TPM
	flags.StringVar(&tpm.Program, "tpm-program", "", "swtpm binary; enables a software TPM")
	flags.StringVar(&tpm.State, "tpm-state", "", "TPM state directory")
	flags.StringVar(&tpm.Socket, "tpm-socket", "", "TPM socket the hypervisor connects to")
	flags.BoolVar(&tpm.Control, "tpm-control", false, "The TPM socket is swtpm's control channel (QEMU)")
	flags.StringVar(&tpm.Log, "tpm-log", "", "swtpm log file")
	flags.StringVar(&tpm.PIDFile, "tpm-pidfile", "", "swtpm PID file")
	flags.StringVar(&tpm.ExitedMarker, "tpm-exited", "", "File created if swtpm ends while the hypervisor runs")
	_ = flags.Parse(args)
	if *status == "" {
		_, _ = fmt.Fprintln(os.Stderr, "--status is required")
		os.Exit(125)
	}
	o := supervisor.Options{Status: *status, QMPEvents: *events, Reboots: *reboots, RebootDisk: *rebootDisk, Command: flags.Args()}
	if tpm.Program != "" {
		o.TPM = &tpm
	}
	code, e := supervisor.Run(o)
	if e != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise:", e)
	}
	os.Exit(code)
}
