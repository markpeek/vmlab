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
	"unicode"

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
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		if errors.Is(err, syscall.EACCES) {
			return response, socketPermissionError(socket, err, systemGroups{})
		}
		return response, err
	}
	defer func() { _ = conn.Close() }()
	if err = json.NewEncoder(conn).Encode(r); err != nil {
		return response, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	b, err := bufio.NewReader(io.LimitReader(conn, 64*1024*1024)).ReadBytes('\n')
	if err != nil {
		return response, err
	}
	if err = json.Unmarshal(b, &response); err != nil {
		return response, err
	}
	if response.Version != protocol.Version {
		return response, fmt.Errorf("unsupported response version %d", response.Version)
	}
	return response, nil
}
func Command() *cobra.Command {
	var socket string
	var jsonOutput bool
	root := &cobra.Command{
		Use:           "vmlab",
		Short:         "Disposable kernel-debugging VM labs",
		Version:       "0.1.0",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&socket, "socket", config.DefaultSocket, "Controller socket")
	root.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Print complete JSON response")
	groups := map[string]*cobra.Command{}
	for _, g := range []string{"host", "template", "kernel", "vm", "run"} {
		cmd := &cobra.Command{Use: g}
		root.AddCommand(cmd)
		groups[g] = cmd
	}
	groups["vm tpm"] = &cobra.Command{Use: "tpm", Short: "Manage a VM's TPM"}
	groups["vm"].AddCommand(groups["vm tpm"])
	groups["vm generation"] = &cobra.Command{Use: "generation", Short: "Manage generations of a VM's build"}
	groups["vm"].AddCommand(groups["vm generation"])
	add := func(group, use string, operation protocol.Operation, nargs int) *cobra.Command {
		r := protocol.Request{Version: protocol.Version, Operation: operation}
		var size, memory, publicKey string
		var cpus, gdb uint16
		var generation uint32
		cmd := &cobra.Command{Use: use, Args: cobra.ExactArgs(nargs)}
		many := slices.Contains(multipleNames, operation)
		if many {
			cmd.Use, cmd.Args = strings.Replace(use, "NAME", "NAME...", 1), cobra.MinimumNArgs(1)
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			names := args[:min(len(args), 1)]
			if many {
				names = args
			}
			if nargs > 0 {
				r.Name = args[0]
			}
			if nargs == 2 {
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
			if cmd.Flags().Changed("generation") {
				if len(names) > 1 {
					return fmt.Errorf("--generation applies to one VM; start the others separately")
				}
				r.Generation = &generation
			}
			if (operation == protocol.VMCreate || operation == protocol.RunStart) && !cmd.Flags().Changed("network") {
				network, err := defaultNetwork()
				if err != nil {
					return err
				}
				if r.Network = network; network != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "vmlab: network: %s (from client.toml)\n", network)
				}
			}
			if (operation == protocol.VMCreate || operation == protocol.RunStart) && !r.NoSSHKey {
				key, _, err := resolvePublicKey(publicKey)
				if err != nil {
					return err
				}
				if r.PublicKey = key; key == "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "vmlab: warning: no SSH public key found, so the guest gets only the host's ssh_authorized_keys; set identity or public_key in vmlab/client.toml, %s, or --public-key\n", PublicKeyVariable)
				}
			}
			if operation == protocol.VMGenerationPin {
				n, err := strconv.ParseUint(args[1], 10, 32)
				if err != nil {
					return fmt.Errorf("invalid generation %q", args[1])
				}
				g := uint32(n)
				r.Source, r.Generation, r.Kernel = "", &g, args[2]
			}
			if len(names) == 0 {
				response, err := send(cmd, socket, jsonOutput, r)
				if err != nil {
					return err
				}
				return output(cmd, jsonOutput, operation, "", false, response)
			}
			return each(cmd, socket, jsonOutput, r, names)
		}
		f := cmd.Flags()
		switch operation {
		case protocol.HostInit, protocol.TemplateRemove, protocol.VMDestroy:
			f.BoolVar(&r.Confirm, "confirm", false, "Confirm destruction")
		case protocol.KernelRegister:
			f.StringVar(&r.Kind, "kind", model.KernelKindBuild, "build (a kernel build tree) or bundle")
			f.StringVar(&r.GuestOS, "guest-os", model.FreeBSD, "Guest operating system: freebsd or linux")
			f.StringArrayVar(&r.ModuleDirs, "modules", nil, "Directory of out-of-tree modules to include")
		case protocol.RunAnalyze:
			f.StringArrayVar(&r.Modules, "module", nil, "Kernel module to load debug information for (FreeBSD: with sibling .ko.debug); the run kernel's out-of-tree modules load without it")
		case protocol.RunStart, protocol.VMCreate, protocol.VMSetKernel:
			if operation != protocol.VMSetKernel {
				f.StringVar(&r.Template, "template", "", "Template name")
				_ = cmd.MarkFlagRequired("template")
			}
			f.StringVar(&r.Kernel, "kernel", "", "Named kernel to boot")
			f.StringVar(&r.Build, "build", "", "Kernel build tree to follow; vm build takes new generations from it")
			f.StringArrayVar(&r.ModuleDirs, "modules", nil, "With --build: directory of out-of-tree modules to include")
			f.StringVar(&r.Kind, "kind", "", "With --build: build (default) or bundle")
			cmd.MarkFlagsOneRequired("kernel", "build")
			cmd.MarkFlagsMutuallyExclusive("kernel", "build")
			if operation == protocol.VMSetKernel {
				break
			}
			f.StringVar(&r.KernelArgs, "kernel-args", "", "Extra Linux kernel arguments for direct kernel boot")
			f.StringVar(&r.Network, "network", "", "lab, or outbound for a second NIC with internet access where the host allows it (default: network in vmlab/client.toml, else lab)")
			f.StringVar(&r.Provisioning, "provisioning", "", "FreeBSD guests: mount (the host edits the root) or seed (the template's vmlab hook applies a seed disk); default: seed for ZFS-root templates and on Linux hosts, else mount")
			f.StringVar(&r.DumpMethod, "dump-method", "", "Crash capture: dump-disk, guest-memory or kdump (default for the guest and host)")
			f.StringVar(&r.TPM, "tpm", "", "TPM 2.0 device: swtpm (a software TPM per VM) or none (default: the template's)")
			f.StringVar(&r.Hypervisor, "hypervisor", "", "bhyve or qemu; qemu on a bhyve host emulates the guest, where allow_emulation is set (default: the host's for the guest's architecture; host doctor lists each architecture's)")
			f.BoolVar(&r.GuestDebug, "guest-debug", false, "Also install the kernel's .debug files in the guest's /boot/kernel (FreeBSD), for debugging inside the guest")
			f.StringVar(&publicKey, "public-key", "", "SSH public key file to authorize in the guest (default: "+PublicKeyVariable+", then public_key in vmlab/client.toml, then the identity's .pub file)")
			f.BoolVar(&r.NoSSHKey, "no-ssh-key", false, "Send no public key, create the VM even if no SSH key reaches the guest, and then leave the guest's authorized_keys as the template has it")
			cmd.MarkFlagsMutuallyExclusive("public-key", "no-ssh-key")
			f.StringArrayVar(&r.DataDisks, "disk", nil, "Add a blank data disk of this size, such as 50G; repeat for more (host doctor shows the limits)")
			f.StringVar(&memory, "memory", "", "Guest memory, such as 4G (default: default_memory)")
			f.Uint16Var(&cpus, "cpus", 0, "vCPU count (default: default_cpus)")
			if operation == protocol.VMCreate {
				f.StringArrayVar(&r.Passthrough, "passthrough", nil, "Allowlisted PCI selector")
				f.BoolVar(&r.Share9P, "share-9p", false, "Private disposable 9P share")
				f.Uint16Var(&gdb, "gdb-port", 0, "Loopback GDB port")
				f.BoolVar(&r.Disposable, "disposable", false, "Allow cleanup without confirmation")
			}
		case protocol.TemplateImport:
			f.StringVar(&size, "size", "", "Template volume size")
			f.StringVar(&r.GuestOS, "guest-os", model.FreeBSD, "Guest operating system: freebsd or linux")
			f.StringVar(&r.RootDevice, "root-device", "", "Linux root= argument for direct kernel boot, such as /dev/vda1")
			f.StringVar(&r.Arch, "arch", "amd64", "Guest architecture: amd64, arm64 or i386")
			f.StringVar(&r.TPM, "tpm", "", "Default TPM for VMs created from this template: swtpm or none")
		case protocol.VMLogs:
			f.Uint64Var(&r.Lines, "lines", 200, "Number of lines")
		case protocol.VMSet:
			f.StringVar(&memory, "memory", "", "Guest memory, such as 4G")
			f.Uint16Var(&cpus, "cpus", 0, "vCPU count")
			f.StringVar(&r.Network, "network", "", "lab, or outbound for a second NIC with internet access")
			cmd.MarkFlagsOneRequired("cpus", "memory", "network")
		case protocol.VMStart:
			f.Uint32Var(&generation, "generation", 0, "Boot this generation of the VM's build, which becomes current")
			f.BoolVar(&r.Repair, "repair", false, "If the guest's root file system is damaged, repair it (fsck_ffs -y for FreeBSD guests, e2fsck -fy for Linux guests on QEMU), which can remove damaged files")
		case protocol.VMStop:
			f.BoolVar(&r.Force, "force", false, "Force poweroff")
		case protocol.VMTPMReset:
			f.BoolVar(&r.Confirm, "confirm", false, "Confirm discarding a non-disposable VM's TPM identity")
		}
		groups[group].AddCommand(cmd)
		return cmd
	}
	add("host", "init", protocol.HostInit, 0)
	add("host", "doctor", protocol.HostDoctor, 0)
	add("template", "import NAME SOURCE", protocol.TemplateImport, 2)
	add("template", "list", protocol.TemplateList, 0)
	add("template", "remove NAME", protocol.TemplateRemove, 1)
	add("kernel", "register NAME SOURCE", protocol.KernelRegister, 2).Short = "Store a named kernel from a build tree or bundle"
	add("kernel", "list", protocol.KernelList, 0).Short = "List named kernels, their size and users"
	add("kernel", "remove NAME", protocol.KernelRemove, 1).Short = "Remove a named kernel no VM uses"
	add("vm", "list", protocol.VMList, 0)
	add("vm", "build NAME", protocol.VMBuild, 1).Short = "Take a generation of the VM's build if it changed; the next start boots it"
	add("vm", "generations NAME", protocol.VMGenerations, 1).Short = "List the generations of a VM's build"
	add("vm", "set NAME", protocol.VMSet, 1).Short = "Change a stopped VM's vCPUs or memory for its next start"
	add("vm", "set-kernel NAME", protocol.VMSetKernel, 1).Short = "Switch a stopped VM to another named kernel or build"
	add("vm generation", "pin NAME GENERATION KERNEL", protocol.VMGenerationPin, 3).Short = "Keep a generation as a named kernel"
	add("run", "export NAME", protocol.RunExport, 1).Short = "Copy the latest run's kernel files into it, for analysis elsewhere"
	add("vm tpm", "reset NAME", protocol.VMTPMReset, 1).Short = "Return a stopped VM's TPM to its manufactured state"
	for verb, operation := range map[string]protocol.Operation{
		"create":  protocol.VMCreate,
		"destroy": protocol.VMDestroy,
		"logs":    protocol.VMLogs,
		"reset":   protocol.VMReset,
		"start":   protocol.VMStart,
		"stats":   protocol.VMStats,
		"status":  protocol.VMStatus,
		"stop":    protocol.VMStop,
	} {
		add("vm", verb+" NAME", operation, 1)
	}
	for verb, operation := range map[string]protocol.Operation{
		"analyze": protocol.RunAnalyze,
		"clean":   protocol.RunClean,
		"collect": protocol.RunCollect,
		"start":   protocol.RunStart,
		"status":  protocol.RunStatus,
	} {
		cmd := add("run", verb+" NAME", operation, 1)
		if operation == protocol.RunClean {
			cmd.Short = "Destroy a run's VM; its collected runs stay (run remove deletes them)"
		}
	}
	for _, verb := range []string{"console", "ssh", "push", "pull"} {
		var remote Remote
		var connectTimeout uint16
		cmd := &cobra.Command{Use: verb + " NAME", Args: cobra.MinimumNArgs(1)}
		if verb == "console" {
			cmd.Args = cobra.ExactArgs(1)
		}
		if verb == "push" || verb == "pull" {
			cmd.Use += " SOURCE DESTINATION"
			cmd.Args = cobra.ExactArgs(3)
		}
		if verb == "ssh" {
			cmd.Use += " [-- COMMAND...]"
		}
		if verb != "console" {
			remoteFlags(cmd, &remote, &connectTimeout)
		}
		if verb == "push" || verb == "pull" {
			cmd.Flags().BoolVarP(&remote.Recursive, "recursive", "r", false, "Copy directories recursively")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if verb != "console" {
				if err := remote.resolve(cmd, connectTimeout); err != nil {
					return err
				}
			}
			op := protocol.VMStatus
			if verb == "console" {
				op = protocol.VMConsole
			}
			response, err := RPC(cmd.Context(), socket, protocol.Request{
				Version:   protocol.Version,
				Operation: op,
				Name:      args[0],
			})
			if err != nil {
				return err
			}
			if jsonOutput || !response.OK {
				return output(cmd, jsonOutput, op, args[0], false, response)
			}
			if verb == "console" {
				var path string
				if err = json.Unmarshal(response.Data, &path); err != nil {
					return err
				}
				return Attach(cmd.Context(), path, os.Stdin, os.Stdout)
			}
			var vm model.VM
			if err = json.Unmarshal(response.Data, &vm); err != nil {
				return err
			}
			if vm.Phase != model.Running {
				return fmt.Errorf("VM is not running")
			}
			program, argv, err := RemoteArgs(verb, vm, remote, args[1:])
			if err != nil {
				return err
			}
			child := exec.CommandContext(cmd.Context(), program, argv...)
			child.Stdin = os.Stdin
			child.Stdout = cmd.OutOrStdout()
			child.Stderr = cmd.ErrOrStderr()
			if err = child.Run(); err != nil {
				if exit, ok := err.(*exec.ExitError); ok {
					code := exit.ExitCode()
					if code < 0 {
						code = 128 + int(exit.Sys().(syscall.WaitStatus).Signal())
					}
					return &ExitError{code, err}
				}
				return err
			}
			return nil
		}
		groups["vm"].AddCommand(cmd)
	}
	groups["vm"].AddCommand(waitCommand(&socket, &jsonOutput))
	groups["run"].AddCommand(runListCommand(&socket, &jsonOutput), runRemoveCommand(&socket, &jsonOutput), runTestCommand(&socket, &jsonOutput))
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
func (r *Remote) resolve(cmd *cobra.Command, connectTimeout uint16) (err error) {
	if cmd.Flags().Changed("connect-timeout") {
		if connectTimeout == 0 {
			return fmt.Errorf("--connect-timeout must be positive")
		}
		r.Options = append(r.Options, fmt.Sprintf("ConnectTimeout=%d", connectTimeout))
	}
	for _, option := range r.Options {
		if err = validateSSHOption(option); err != nil {
			return err
		}
	}
	r.Identity, err = resolveIdentity(r.Identity)
	return err
}

func waitCommand(socket *string, jsonOutput *bool) *cobra.Command {
	var remote Remote
	var connectTimeout uint16
	var ssh bool
	var timeout uint32
	cmd := &cobra.Command{
		Use:   "wait NAME",
		Short: "Wait until a VM runs and, with --ssh, its guest accepts commands",
		Args:  cobra.ExactArgs(1),
	}
	remoteFlags(cmd, &remote, &connectTimeout)
	cmd.Flags().BoolVar(&ssh, "ssh", false, "Also wait until the guest runs a command over SSH, on the booted kernel's release if it records one")
	cmd.Flags().Uint32Var(&timeout, "timeout", 300, "Seconds to wait")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if ssh {
			if err := remote.resolve(cmd, connectTimeout); err != nil {
				return err
			}
		}
		return runWait(cmd.Context(), newWaiter(*socket, args[0], remote), cmd.OutOrStdout(), *jsonOutput, args[0], ssh, time.Duration(timeout)*time.Second)
	}
	return cmd
}

// multipleNames are the operations a command can repeat for several names:
// "vmlab vm stop a b c" sends one request per name.
var multipleNames = []protocol.Operation{
	protocol.KernelRemove,
	protocol.RunClean,
	protocol.RunCollect,
	protocol.RunStatus,
	protocol.TemplateRemove,
	protocol.VMDestroy,
	protocol.VMReset,
	protocol.VMStart,
	protocol.VMStatus,
	protocol.VMStop,
}

// each sends r once for every name, in order. A failure doesn't stop the
// rest; the command then exits with status 2. Failures are reported with
// the name when there are several, and field lists are separated by a
// blank line.
func each(cmd *cobra.Command, socket string, jsonOutput bool, r protocol.Request, names []string) error {
	many := len(names) > 1
	failed, shown := 0, false
	for _, name := range names {
		r.Name = name
		response, err := send(cmd, socket, jsonOutput, r)
		// A no to a confirmation skips this name; with one name, it's the
		// command's outcome.
		var declined *ExitError
		if errors.As(err, &declined) && declined.Code == 1 {
			if !many {
				return err
			}
			failed++
			continue
		}
		// A request that never got an answer, such as while the daemon
		// restarts, is one name's failure too; only an interrupt ends
		// the loop.
		var exit *ExitError
		if err != nil && many && !errors.As(err, &exit) && cmd.Context().Err() == nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "vmlab: %s: %v\n", name, err)
			failed++
			continue
		}
		if err != nil {
			return err
		}
		block := r.Operation == protocol.RunStatus || r.Operation == protocol.VMStatus
		if shown && block && response.OK && !jsonOutput {
			if _, err = fmt.Fprintln(cmd.OutOrStdout()); err != nil {
				return err
			}
		}
		err = output(cmd, jsonOutput, r.Operation, name, many, response)
		switch {
		case errors.As(err, &exit):
			failed++
		case err != nil:
			return err
		default:
			shown = true
		}
	}
	switch {
	case failed == 0:
		return nil
	case !many:
		return &ExitError{2, fmt.Errorf("request failed")}
	}
	return &ExitError{2, fmt.Errorf("%d of %d requests failed", failed, len(names))}
}

// output prints a response and turns a failure into exit status 2. A
// success without data names what it acted on. With several names, a
// failure is prefixed with its name. A failure's message goes to stderr,
// except with --json, where the response is the output, and for host
// doctor, whose failed checks are its report.
func output(cmd *cobra.Command, jsonOutput bool, operation protocol.Operation, name string, many bool, response protocol.Response) error {
	if !response.OK && !jsonOutput && operation != protocol.HostDoctor {
		message := printable(response.Message)
		if many {
			message = printable(name) + ": " + message
		}
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab:", message)
		return &ExitError{2, fmt.Errorf("%s", response.Message)}
	}
	if response.OK && !jsonOutput && name != "" && (len(response.Data) == 0 || string(response.Data) == "null") {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", printable(response.Message), printable(name))
		return err
	}
	if err := render(cmd.OutOrStdout(), jsonOutput, operation, response); err != nil {
		return err
	}
	if !response.OK {
		return &ExitError{2, fmt.Errorf("%s", response.Message)}
	}
	return nil
}

func render(w io.Writer, jsonOutput bool, operation protocol.Operation, response protocol.Response) error {
	if jsonOutput {
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		return e.Encode(response)
	}
	if operation == protocol.HostDoctor {
		return renderDoctor(w, response)
	}
	if !response.OK || len(response.Data) == 0 || string(response.Data) == "null" {
		_, err := fmt.Fprintln(w, printable(response.Message))
		return err
	}
	switch operation {
	case protocol.KernelList, protocol.VMGenerations:
		return renderKernels(w, response.Data, operation == protocol.VMGenerations)
	case protocol.KernelRegister, protocol.VMBuild, protocol.VMGenerationPin:
		return renderKernel(w, response.Message, response.Data)
	case protocol.RunAnalyze, protocol.RunCollect, protocol.RunExport:
		return renderPath(w, response)
	case protocol.RunList, protocol.RunRemove:
		return renderRuns(w, response.Data, operation == protocol.RunRemove)
	case protocol.RunStart, protocol.VMCreate, protocol.VMReset, protocol.VMSet, protocol.VMSetKernel, protocol.VMStart, protocol.VMStop, protocol.VMTPMReset:
		return renderVMChange(w, operation, response)
	case protocol.RunStatus, protocol.VMStatus:
		return renderStatus(w, response.Data)
	case protocol.TemplateImport:
		return renderTemplate(w, response)
	case protocol.TemplateList:
		return renderTemplates(w, response.Data)
	case protocol.VMList:
		return renderVMs(w, response.Data)
	case protocol.VMLogs:
		return renderLogs(w, response.Data)
	case protocol.VMStats:
		return renderStats(w, response.Data)
	}
	_, err := fmt.Fprintln(w, printable(response.Message))
	return err
}

// architectures shows how the host runs each architecture in m, naming the
// hypervisors --hypervisor can choose from in choices; a daemon that sends
// no choices gets m's ways alone.
func architectures(m map[string]string, choices map[string]map[string]string) string {
	out := []string{}
	for _, arch := range slices.Sorted(maps.Keys(m)) {
		how := m[arch]
		if ways := choices[arch]; len(ways) > 0 {
			var list []string
			for _, hypervisor := range slices.Sorted(maps.Keys(ways)) {
				list = append(list, hypervisor+" "+ways[hypervisor])
			}
			how = strings.Join(list, ", ")
		}
		out = append(out, arch+" ("+how+")")
	}
	return strings.Join(out, "; ")
}

// kernelLabel is what a VM boots: a named kernel, or a build's generation.
func kernelLabel(vm model.VM) string {
	if vm.Build != nil {
		return fmt.Sprintf("%s#%d (build)", vm.Name, vm.Generation)
	}
	return vm.Kernel
}

// kernelUse mirrors the controller's report of a kernel and its users.
type kernelUse struct {
	model.Kernel
	Bytes       uint64   `json:"bytes"`
	UniqueBytes uint64   `json:"unique_bytes"`
	VMs         []string `json:"vms"`
	Runs        int      `json:"runs"`
	Current     bool     `json:"current"`
	Booted      bool     `json:"booted"`
	PinnedAs    []string `json:"pinned_as"`
}

// renderKernel summarizes one kernel; its file list is for --json.
func renderKernel(w io.Writer, message string, data json.RawMessage) error {
	var kern model.Kernel
	if err := json.Unmarshal(data, &kern); err != nil {
		return err
	}
	var total uint64
	for _, f := range kern.Files {
		total += f.Bytes
	}
	line := fmt.Sprintf("%s\n%s: %d files, %s, %s new", message, kern.Name, len(kern.Files), mib(total), mib(kern.NewBytes))
	if n := len(kern.Changed); n > 0 {
		shown := kern.Changed[:min(n, 8)]
		line += "; changed: " + strings.Join(shown, ", ")
		if n > len(shown) {
			line += fmt.Sprintf(" and %d more", n-len(shown))
		}
	}
	_, err := fmt.Fprintln(w, line)
	return err
}

func mib(n uint64) string { return fmt.Sprintf("%.0fM", float64(n)/(1<<20)) }

// renderKernels prints named kernels, or a VM's generations.
func renderKernels(w io.Writer, data json.RawMessage, generations bool) error {
	var list []kernelUse
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		_, err := fmt.Fprintln(w, "no kernels")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header := "NAME\tGUEST\tARCH\tRELEASE\tFILES\tSIZE\tONLY HERE\tVMS\tRUNS"
	if generations {
		header = "GENERATION\tCREATED\tFILES\tCHANGED\tNEW\tSTATE\tRUNS\tPINNED AS"
	}
	if _, err := fmt.Fprintln(tw, header); err != nil {
		return err
	}
	for _, use := range list {
		var err error
		if generations {
			state := []string{}
			if use.Current {
				state = append(state, "current")
			}
			if use.Booted {
				state = append(state, "booted")
			}
			_, err = fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%s\t%s\t%d\t%s\n", use.Generation, time.Unix(int64(use.CreatedAt), 0).Format(time.DateTime), len(use.Files), len(use.Changed), mib(use.NewBytes), strings.Join(state, ","), use.Runs, strings.Join(use.PinnedAs, ","))
		} else {
			release := use.Release
			if release == "" {
				release = "-"
			}
			_, err = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%d\n", use.Name, use.GuestOS(), use.Arch(), release, len(use.Files), mib(use.Bytes), mib(use.UniqueBytes), strings.Join(use.VMs, ","), use.Runs)
		}
		if err != nil {
			return err
		}
	}
	return tw.Flush()
}

// exitLabel describes why a VM stopped: its exit reason, and the raw status
// only when the reason doesn't explain it. Records written before reasons
// were kept fall back to bhyve's documented statuses.
func exitLabel(vm model.VM) string {
	reason := vm.ExitReason
	if reason == "" && vm.ExitStatus != nil && vm.Hypervisor() == config.Bhyve {
		reason = model.BhyveExitReason(*vm.ExitStatus)
	}
	switch {
	case vm.ExitStatus == nil:
		return reason
	case reason == "":
		return fmt.Sprintf("exit %d", *vm.ExitStatus)
	case reason == model.ExitError:
		return fmt.Sprintf("%s, exit %d", reason, *vm.ExitStatus)
	}
	return reason
}

// renderVMs prints one line per VM; --json gives the complete records.
func renderVMs(w io.Writer, data json.RawMessage) error {
	var vms []model.VM
	if err := json.Unmarshal(data, &vms); err != nil {
		return err
	}
	if len(vms) == 0 {
		_, err := fmt.Fprintln(w, "no VMs")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "NAME\tPHASE\tPID\tADDRESS\tNET\tGUEST\tARCH\tHYPERVISOR\tTEMPLATE\tKERNEL"); err != nil {
		return err
	}
	problems := []string{}
	for _, vm := range vms {
		if vm.Problem != "" {
			problems = append(problems, vm.Name+": "+printable(vm.Problem))
			if _, err := fmt.Fprintf(tw, "%s\tunloadable\t-\t-\t-\t-\t-\t-\t-\t-\n", vm.Name); err != nil {
				return err
			}
			continue
		}
		phase := string(vm.Phase)
		if vm.GuestState != "" {
			phase += " (" + vm.GuestState + ")"
		} else if label := exitLabel(vm); (vm.Phase == model.Stopped || vm.Phase == model.Collected) && label != "" {
			phase += " (" + label + ")"
		}
		hypervisor := vm.Hypervisor()
		if vm.Emulated {
			hypervisor += " (emulated)"
		}
		pid := "-"
		if vm.PID != nil {
			pid = strconv.FormatUint(uint64(*vm.PID), 10)
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", vm.Name, phase, pid, vm.Address, networkName(vm), vm.GuestOS(), vm.Arch(), hypervisor, vm.Template, kernelLabel(vm)); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, p := range problems {
		if _, err := fmt.Fprintln(w, p); err != nil {
			return err
		}
	}
	return nil
}

// printable replaces control and format characters, so text from the
// daemon, which may quote a record's values, can't drive the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != ' ' && !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
}
