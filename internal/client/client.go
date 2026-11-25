// Package client implements unprivileged control and SSH/console conveniences.
package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"

	"github.com/spf13/cobra"
)

type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }
func RPC(ctx context.Context, socket string, r protocol.Request) (protocol.Response, error) {
	var response protocol.Response
	conn, e := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", socket)
	if e != nil {
		if errors.Is(e, syscall.EACCES) {
			return response, socketPermissionError(socket, e, systemGroups{})
		}
		return response, e
	}
	defer func() { _ = conn.Close() }()
	if e = json.NewEncoder(conn).Encode(r); e != nil {
		return response, e
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	b, e := bufio.NewReader(io.LimitReader(conn, 64*1024*1024)).ReadBytes('\n')
	if e != nil {
		return response, e
	}
	if e = json.Unmarshal(b, &response); e != nil {
		return response, e
	}
	if response.Version != protocol.Version {
		return response, fmt.Errorf("unsupported response version %d", response.Version)
	}
	return response, nil
}
func Command() *cobra.Command {
	var socket string
	var jsonOutput bool
	root := &cobra.Command{Use: "vmlab", Short: "Disposable kernel-debugging VM labs", Version: "0.1.0", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVar(&socket, "socket", config.DefaultSocket, "Controller socket")
	root.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Print complete JSON response")
	groups := map[string]*cobra.Command{}
	for _, g := range []string{"host", "template", "symbols", "vm", "run"} {
		cmd := &cobra.Command{Use: g}
		root.AddCommand(cmd)
		groups[g] = cmd
	}
	groups["vm tpm"] = &cobra.Command{Use: "tpm", Short: "Manage a VM's TPM"}
	groups["vm"].AddCommand(groups["vm tpm"])
	add := func(group, use, operation string, n int) *cobra.Command {
		r := protocol.Request{Version: protocol.Version, Operation: operation}
		var size, memory string
		var cpus, gdb uint16
		cmd := &cobra.Command{Use: use, Args: cobra.ExactArgs(n)}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if n > 0 {
				r.Name = args[0]
			}
			if n > 1 {
				r.Source = args[1]
			}
			if cmd.Flags().Changed("size") {
				r.Size = &size
			}
			if cmd.Flags().Changed("memory") {
				r.Memory = &memory
			}
			if cmd.Flags().Changed("cpus") {
				r.CPUs = &cpus
			}
			if cmd.Flags().Changed("gdb-port") {
				r.GDBPort = &gdb
			}
			response, e := RPC(cmd.Context(), socket, r)
			if e != nil {
				return e
			}
			if e = render(cmd.OutOrStdout(), jsonOutput, operation, response); e != nil {
				return e
			}
			if !response.OK {
				return &ExitError{2, fmt.Errorf("%s", response.Message)}
			}
			return nil
		}
		f := cmd.Flags()
		switch operation {
		case "template_import":
			f.StringVar(&size, "size", "", "Template volume size")
			f.StringVar(&r.GuestOS, "guest-os", "freebsd", "Guest operating system: freebsd or linux")
			f.StringVar(&r.RootDevice, "root-device", "", "Linux root= argument for direct kernel boot, such as /dev/vda1")
			f.StringVar(&r.Arch, "arch", "amd64", "Guest architecture: amd64 or arm64")
			f.StringVar(&r.TPM, "tpm", "", "Default TPM for VMs created from this template: swtpm or none")
		case "host_init", "template_remove", "vm_destroy":
			f.BoolVar(&r.Confirm, "confirm", false, "Confirm destruction")
		case "vm_tpm_reset":
			f.BoolVar(&r.Confirm, "confirm", false, "Confirm discarding a non-disposable VM's TPM identity")
		case "symbols_register":
			f.StringVar(&r.Kind, "kind", "host-build", "host-build or bundle")
			f.StringVar(&r.GuestOS, "guest-os", "freebsd", "Guest operating system: freebsd or linux")
		case "vm_create", "run_start":
			f.StringVar(&r.Template, "template", "", "Template name")
			f.StringVar(&r.Symbols, "symbols", "", "Symbol set")
			_ = cmd.MarkFlagRequired("template")
			_ = cmd.MarkFlagRequired("symbols")
			f.StringVar(&r.KernelArgs, "kernel-args", "", "Extra Linux kernel arguments for direct kernel boot")
			f.StringVar(&r.DumpMethod, "dump-method", "", "Crash capture: dump-disk, guest-memory or kdump (default for the guest and host)")
			f.StringVar(&r.TPM, "tpm", "", "TPM 2.0 device: swtpm (a software TPM per VM) or none (default: the template's)")
			f.BoolVar(&r.GuestDebug, "guest-debug", false, "Also install the symbol set's .debug files in the guest's /boot/kernel (FreeBSD), for debugging inside the guest")
			if operation == "vm_create" {
				f.StringVar(&memory, "memory", "", "Guest memory")
				f.Uint16Var(&cpus, "cpus", 0, "vCPU count")
				f.StringArrayVar(&r.Passthrough, "passthrough", nil, "Allowlisted PCI selector")
				f.BoolVar(&r.Share9P, "share-9p", false, "Private disposable 9P share")
				f.Uint16Var(&gdb, "gdb-port", 0, "Loopback GDB port")
				f.BoolVar(&r.Disposable, "disposable", false, "Allow cleanup without confirmation")
			}
		case "vm_start":
			f.BoolVar(&r.Repair, "repair", false, "If the guest's root file system is damaged, repair it with fsck_ffs -y, which can remove damaged files")
		case "vm_stop":
			f.BoolVar(&r.Force, "force", false, "Force poweroff")
		case "vm_logs":
			f.Uint64Var(&r.Lines, "lines", 200, "Number of lines")
		case "run_analyze":
			f.StringArrayVar(&r.Modules, "module", nil, "Kernel module to load symbols for (FreeBSD: with sibling .ko.debug)")
		}
		groups[group].AddCommand(cmd)
		return cmd
	}
	add("host", "init", "host_init", 0)
	add("host", "doctor", "host_doctor", 0)
	add("template", "import NAME SOURCE", "template_import", 2)
	add("template", "list", "template_list", 0)
	add("template", "remove NAME", "template_remove", 1)
	add("symbols", "register NAME SOURCE", "symbols_register", 2)
	add("symbols", "list", "symbols_list", 0)
	add("vm", "list", "vm_list", 0)
	add("vm tpm", "reset NAME", "vm_tpm_reset", 1).Short = "Return a stopped VM's TPM to its manufactured state"
	for _, verb := range []string{"create", "start", "status", "stats", "stop", "reset", "destroy", "logs"} {
		add("vm", verb+" NAME", "vm_"+verb, 1)
	}
	for _, verb := range []string{"start", "status", "collect", "analyze", "clean"} {
		add("run", verb+" NAME", "run_"+verb, 1)
	}
	for _, verb := range []string{"console", "ssh", "push", "pull"} {
		var remote Remote
		var connectTimeout uint16
		v := verb
		cmd := &cobra.Command{Use: v + " NAME", Args: cobra.MinimumNArgs(1)}
		if v == "console" {
			cmd.Args = cobra.ExactArgs(1)
		}
		if v == "push" || v == "pull" {
			cmd.Use += " SOURCE DESTINATION"
			cmd.Args = cobra.ExactArgs(3)
		}
		if v == "ssh" {
			cmd.Use += " [-- COMMAND...]"
		}
		if v != "console" {
			remoteFlags(cmd, &remote, &connectTimeout)
		}
		if v == "push" || v == "pull" {
			cmd.Flags().BoolVarP(&remote.Recursive, "recursive", "r", false, "Copy directories recursively")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if v != "console" {
				if e := remote.resolve(cmd, connectTimeout); e != nil {
					return e
				}
			}
			op := "vm_status"
			if v == "console" {
				op = "vm_console"
			}
			response, e := RPC(cmd.Context(), socket, protocol.Request{Version: protocol.Version, Operation: op, Name: args[0]})
			if e != nil {
				return e
			}
			if jsonOutput || !response.OK {
				if e = render(cmd.OutOrStdout(), jsonOutput, op, response); e != nil {
					return e
				}
				if !response.OK {
					return &ExitError{2, fmt.Errorf("%s", response.Message)}
				}
				return nil
			}
			if v == "console" {
				var path string
				if e = json.Unmarshal(response.Data, &path); e != nil {
					return e
				}
				return Attach(cmd.Context(), path, os.Stdin, os.Stdout)
			}
			var vm model.VM
			if e = json.Unmarshal(response.Data, &vm); e != nil {
				return e
			}
			if vm.Phase != model.Running {
				return fmt.Errorf("VM is not running")
			}
			program, argv, e := RemoteArgs(v, vm, remote, args[1:])
			if e != nil {
				return e
			}
			child := exec.CommandContext(cmd.Context(), program, argv...)
			child.Stdin = os.Stdin
			child.Stdout = cmd.OutOrStdout()
			child.Stderr = cmd.ErrOrStderr()
			if e = child.Run(); e != nil {
				if exit, ok := e.(*exec.ExitError); ok {
					code := exit.ExitCode()
					if code < 0 {
						code = 128 + int(exit.Sys().(syscall.WaitStatus).Signal())
					}
					return &ExitError{code, e}
				}
				return e
			}
			return nil
		}
		groups["vm"].AddCommand(cmd)
	}
	groups["vm"].AddCommand(waitCommand(&socket, &jsonOutput))
	return root
}

// remoteFlags adds the flags of commands that connect to a guest.
func remoteFlags(cmd *cobra.Command, remote *Remote, connectTimeout *uint16) {
	f := cmd.Flags()
	f.StringVarP(&remote.Identity, "identity", "i", "", "Client SSH private key (default: "+IdentityVariable+", then identity in vmlab/client.toml)")
	f.Uint16Var(connectTimeout, "connect-timeout", 10, "Seconds to wait for the guest's SSH server")
	f.StringArrayVar(&remote.Options, "ssh-option", nil, "ssh option KEY=VALUE: "+strings.Join(sshOptions, ", "))
}

// resolve completes the connection settings from flags and defaults.
func (r *Remote) resolve(cmd *cobra.Command, connectTimeout uint16) (e error) {
	if cmd.Flags().Changed("connect-timeout") {
		if connectTimeout == 0 {
			return fmt.Errorf("--connect-timeout must be positive")
		}
		r.Options = append(r.Options, fmt.Sprintf("ConnectTimeout=%d", connectTimeout))
	}
	for _, option := range r.Options {
		if e = validateSSHOption(option); e != nil {
			return e
		}
	}
	r.Identity, e = resolveIdentity(r.Identity)
	return e
}

func waitCommand(socket *string, jsonOutput *bool) *cobra.Command {
	var remote Remote
	var connectTimeout uint16
	var ssh bool
	var timeout uint32
	cmd := &cobra.Command{Use: "wait NAME", Short: "Wait until a VM runs and, with --ssh, its guest accepts commands", Args: cobra.ExactArgs(1)}
	remoteFlags(cmd, &remote, &connectTimeout)
	cmd.Flags().BoolVar(&ssh, "ssh", false, "Also wait until the guest runs a command over SSH, on the symbol set's kernel release if it has one")
	cmd.Flags().Uint32Var(&timeout, "timeout", 300, "Seconds to wait")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if ssh {
			if e := remote.resolve(cmd, connectTimeout); e != nil {
				return e
			}
		}
		return runWait(cmd.Context(), newWaiter(*socket, args[0], remote), cmd.OutOrStdout(), *jsonOutput, args[0], ssh, time.Duration(timeout)*time.Second)
	}
	return cmd
}
func render(w io.Writer, jsonOutput bool, operation string, r protocol.Response) error {
	if jsonOutput {
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		return e.Encode(r)
	}
	if operation == "vm_list" && r.OK {
		return renderVMs(w, r.Data)
	}
	if operation == "host_doctor" {
		var d protocol.Doctor
		if e := json.Unmarshal(r.Data, &d); e != nil {
			return e
		}
		checks := d.Checks
		if _, e := fmt.Fprintf(w, "%-48s %-6s DETAIL\n", "CHECK", "STATUS"); e != nil {
			return e
		}
		for _, c := range checks {
			status := "FAIL"
			if c.OK {
				status = "PASS"
			}
			if _, e := fmt.Fprintf(w, "%-48s %-6s %s\n", c.Name, status, c.Detail); e != nil {
				return e
			}
		}
		caps := d.Capabilities
		if _, e := fmt.Fprintf(w, "Hypervisor: %s on %s, storage %s\nGuests: %v\nArchitectures: %v\nDump methods: %v\nAnalyzers: %v\n", caps.Hypervisor, caps.HostOS, caps.Storage, caps.GuestOS, architectures(caps.Architectures), caps.DumpMethods, caps.Analyzers); e != nil {
			return e
		}
		_, e := fmt.Fprintln(w, "Result:", r.Message)
		return e
	}
	if _, e := fmt.Fprintln(w, r.Message); e != nil {
		return e
	}
	if len(r.Data) > 0 {
		var value any
		if e := json.Unmarshal(r.Data, &value); e != nil {
			return e
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(value)
	}
	return nil
}

// architectures lists how a host runs each guest architecture.
func architectures(m map[string]string) string {
	out := []string{}
	for _, arch := range slices.Sorted(maps.Keys(m)) {
		out = append(out, arch+" ("+m[arch]+")")
	}
	return strings.Join(out, ", ")
}

// renderVMs prints one line per VM; --json gives the complete records.
func renderVMs(w io.Writer, data json.RawMessage) error {
	var vms []model.VM
	if e := json.Unmarshal(data, &vms); e != nil {
		return e
	}
	if len(vms) == 0 {
		_, e := fmt.Fprintln(w, "no VMs")
		return e
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, e := fmt.Fprintln(tw, "NAME\tPHASE\tPID\tADDRESS\tGUEST\tARCH\tHYPERVISOR\tTEMPLATE\tSYMBOLS"); e != nil {
		return e
	}
	for _, v := range vms {
		phase := string(v.Phase)
		if v.GuestState != "" {
			phase += " (" + v.GuestState + ")"
		} else if v.Phase == model.Stopped && v.ExitStatus != nil {
			phase += fmt.Sprintf(" (exit %d)", *v.ExitStatus)
		}
		hypervisor := v.Hypervisor()
		if v.Emulated {
			hypervisor += " (emulated)"
		}
		pid := "-"
		if v.PID != nil {
			pid = strconv.FormatUint(uint64(*v.PID), 10)
		}
		if _, e := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", v.Name, phase, pid, v.Address, v.GuestOS(), v.Arch(), hypervisor, v.Template, v.Symbols); e != nil {
			return e
		}
	}
	return tw.Flush()
}
