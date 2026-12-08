package main

import (
	"flag"
	"fmt"
	"os"

	"vmlab/internal/detach"
	"vmlab/internal/supervisor"
)

func main() {
	args, detached, err := detach.Main(os.Args[1:])
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise:", err)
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
	firmwareResets := flags.Int("firmware-resets", 0, "Unmarked guest reboots that continue the VM (0 or 1), for a new UEFI variable store's first boot")
	var tpm supervisor.TPM
	flags.StringVar(&tpm.Program, "tpm-program", "", "swtpm binary; enables a software TPM")
	flags.StringVar(&tpm.State, "tpm-state", "", "TPM state directory")
	flags.StringVar(&tpm.Socket, "tpm-socket", "", "TPM socket the hypervisor connects to")
	flags.BoolVar(&tpm.Control, "tpm-control", false, "The TPM socket is swtpm's control channel (QEMU)")
	flags.StringVar(&tpm.Log, "tpm-log", "", "swtpm log file")
	flags.StringVar(&tpm.PIDFile, "tpm-pidfile", "", "swtpm PID file")
	flags.StringVar(&tpm.ExitedMarker, "tpm-exited", "", "File created if swtpm ends while the hypervisor runs")
	var loader supervisor.Loader
	flags.StringVar(&loader.Memory, "loader-memory", "", "Guest memory for bhyveload; enables loading the kernel before each bhyve run")
	flags.StringVar(&loader.Console, "loader-console", "", "nmdm device bhyveload prints to")
	flags.StringVar(&loader.Disk, "loader-disk", "", "Disk bhyveload reads the guest's loader and kernel from")
	_ = flags.Parse(args)
	if *status == "" {
		_, _ = fmt.Fprintln(os.Stderr, "--status is required")
		os.Exit(125)
	}
	opts := supervisor.Options{
		Status:         *status,
		QMPEvents:      *events,
		Reboots:        *reboots,
		RebootDisk:     *rebootDisk,
		FirmwareResets: *firmwareResets,
		Command:        flags.Args(),
	}
	if tpm.Program != "" {
		opts.TPM = &tpm
	}
	if loader != (supervisor.Loader{}) {
		opts.Loader = &loader
	}
	code, err := supervisor.Run(opts)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlab-supervise:", err)
	}
	os.Exit(code)
}
