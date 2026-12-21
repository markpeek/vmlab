// Package protocol defines the local versioned JSON control protocol.
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
)

// Version is the protocol version. Raise it when a request field is added,
// removed, renamed or changes meaning, or an operation is renamed or removed;
// docs/02-architecture.md has the rule. Version 4 added data disks, provisioning, run selection and network;
// version 5 added hypervisor.
const Version = 5
const MaxRequest = 1024 * 1024

type Request struct {
	Version   int       `json:"version"`
	Operation Operation `json:"operation"`
	Name      string    `json:"name,omitempty"`

	// Inputs: an image or kernel tree to import or register, or a VM's
	// build tree.
	Source     string   `json:"source,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	ModuleDirs []string `json:"module_dirs,omitempty"`
	Size       *string  `json:"size,omitempty"`
	// GuestOS selects the guest operating system of a template or kernel.
	GuestOS string `json:"guest_os,omitempty"`
	// Arch is an imported template's architecture; empty means amd64.
	Arch string `json:"arch,omitempty"`
	// RootDevice is the Linux root= argument recorded with a template.
	RootDevice string `json:"root_device,omitempty"`

	// VM settings, for vm create, run start, vm set and vm set-kernel.
	Template   string  `json:"template,omitempty"`
	Kernel     string  `json:"kernel,omitempty"`
	Build      string  `json:"build,omitempty"`
	Generation *uint32 `json:"generation,omitempty"`
	CPUs       *uint16 `json:"cpus,omitempty"`
	Memory     *string `json:"memory,omitempty"`
	Disposable bool    `json:"disposable,omitempty"`
	// DataDisks are the sizes of a new VM's data disks, such as "50G".
	DataDisks []string `json:"data_disks,omitempty"`
	// Network is a VM's network, NetworkLab or NetworkOutbound; empty keeps
	// a VM's network (vm set) or means lab (vm create, run start).
	Network string `json:"network,omitempty"`
	// Provisioning chooses how a FreeBSD guest is prepared, mount or seed;
	// empty takes the default for the template and host.
	Provisioning string `json:"provisioning,omitempty"`
	// DumpMethod selects how a guest crash is captured.
	DumpMethod string `json:"dump_method,omitempty"`
	// KernelArgs are extra Linux kernel arguments for direct kernel boot.
	KernelArgs string `json:"kernel_args,omitempty"`
	// GuestDebug also installs the kernel's .debug files in a FreeBSD
	// guest's /boot/kernel, for debugging inside the guest.
	GuestDebug bool `json:"guest_debug,omitempty"`
	// Hypervisor runs a new VM under bhyve or qemu instead of the host's
	// default for its architecture; qemu on a bhyve host emulates, where
	// allow_emulation permits.
	Hypervisor string `json:"hypervisor,omitempty"`
	// TPM selects a VM's TPM at creation ("swtpm" or "none"; empty takes
	// the template's) or a template's default at import.
	TPM         string   `json:"tpm,omitempty"`
	Passthrough []string `json:"passthrough,omitempty"`
	Share9P     bool     `json:"share_9p,omitempty"`
	GDBPort     *uint16  `json:"gdb_port,omitempty"`
	// PublicKey is the creating user's SSH public key line, added to the
	// guest's authorized_keys beside ssh_authorized_keys. The client reads
	// it; the daemon only validates the line.
	PublicKey string `json:"public_key,omitempty"`
	// NoSSHKey creates a VM even when no SSH key would reach the guest.
	NoSSHKey bool `json:"no_ssh_key,omitempty"`

	// Options of other operations.
	Confirm bool `json:"confirm,omitempty"`
	Force   bool `json:"force,omitempty"`
	// Repair lets vm_start run a full fsck on a guest root file system that
	// the automatic one can't fix.
	Repair  bool     `json:"repair,omitempty"`
	Lines   uint64   `json:"lines,omitempty"`
	Modules []string `json:"modules,omitempty"`

	// Run selection, for run list and run remove: run directory names, or
	// filters that must all match. Name is the VM filter.
	Runs      []string `json:"runs,omitempty"`
	OlderThan string   `json:"older_than,omitempty"`
	Orphaned  bool     `json:"orphaned,omitempty"`
	All       bool     `json:"all,omitempty"`
}

// Operation names a request. Each is a constant below; the JSON value is
// the constant's string.
type Operation string

// The operations, one per client command.
const (
	HostDoctor      Operation = "host_doctor"
	HostInit        Operation = "host_init"
	KernelList      Operation = "kernel_list"
	KernelRegister  Operation = "kernel_register"
	KernelRemove    Operation = "kernel_remove"
	RunAnalyze      Operation = "run_analyze"
	RunClean        Operation = "run_clean"
	RunCollect      Operation = "run_collect"
	RunExport       Operation = "run_export"
	RunList         Operation = "run_list"
	RunRemove       Operation = "run_remove"
	RunStart        Operation = "run_start"
	RunStatus       Operation = "run_status"
	TemplateImport  Operation = "template_import"
	TemplateList    Operation = "template_list"
	TemplateRemove  Operation = "template_remove"
	VMBuild         Operation = "vm_build"
	VMConsole       Operation = "vm_console"
	VMCreate        Operation = "vm_create"
	VMDestroy       Operation = "vm_destroy"
	VMGenerationPin Operation = "vm_generation_pin"
	VMGenerations   Operation = "vm_generations"
	VMList          Operation = "vm_list"
	VMLogs          Operation = "vm_logs"
	VMReset         Operation = "vm_reset"
	VMSet           Operation = "vm_set"
	VMSetKernel     Operation = "vm_set_kernel"
	VMStart         Operation = "vm_start"
	VMStats         Operation = "vm_stats"
	VMStatus        Operation = "vm_status"
	VMStop          Operation = "vm_stop"
	VMTPMReset      Operation = "vm_tpm_reset"
)

// Operations lists every operation the daemon accepts.
var Operations = []Operation{
	HostDoctor,
	HostInit,
	KernelList,
	KernelRegister,
	KernelRemove,
	RunAnalyze,
	RunClean,
	RunCollect,
	RunExport,
	RunList,
	RunRemove,
	RunStart,
	RunStatus,
	TemplateImport,
	TemplateList,
	TemplateRemove,
	VMBuild,
	VMConsole,
	VMCreate,
	VMDestroy,
	VMGenerationPin,
	VMGenerations,
	VMList,
	VMLogs,
	VMReset,
	VMSet,
	VMSetKernel,
	VMStart,
	VMStats,
	VMStatus,
	VMStop,
	VMTPMReset,
}

func (r Request) Validate() error {
	if r.Version != Version {
		return fmt.Errorf("unsupported protocol version %d; require %d", r.Version, Version)
	}
	if slices.Contains(Operations, r.Operation) {
		return nil
	}
	return fmt.Errorf("unknown operation %q", r.Operation)
}

// Decode reads one request. The version is checked before the fields, so a
// client of another version gets a version error, not an unknown field.
// Unknown fields are refused, so a request is never half understood.
func Decode(data []byte) (Request, error) {
	var r Request
	var version struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &version); err == nil && version.Version != Version {
		return r, fmt.Errorf("unsupported protocol version %d; require %d", version.Version, Version)
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return r, fmt.Errorf("expected one JSON object")
	}
	return r, r.Validate()
}

type Response struct {
	Version int             `json:"version"`
	OK      bool            `json:"ok"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
	// NeedsConfirm marks a refusal that the same request with confirm set
	// would get past, so a client may ask its user and send it again.
	NeedsConfirm bool `json:"needs_confirm,omitempty"`
}

func Status(ok bool, message string, data any) Response {
	r := Response{
		Version: Version,
		OK:      ok,
		Message: message,
	}
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return Failure(err)
		}
		r.Data = b
	}
	return r
}
func Success(message string, data any) Response { return Status(true, message, data) }
func Failure(err error) Response                { return Response{Version: Version, Message: err.Error()} }

type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	// Warn marks a passing check that needs attention.
	Warn bool `json:"warn,omitempty"`
}

// Capabilities describes what this host supports, so clients and agents can
// choose a workflow instead of discovering limits through failures.
type Capabilities struct {
	Hypervisor  string   `json:"hypervisor"`
	HostOS      string   `json:"host_os"`
	Storage     string   `json:"storage"`
	GuestOS     []string `json:"guest_os"`
	DumpMethods []string `json:"dump_methods"`
	Analyzers   []string `json:"analyzers"`
	GDBStub     bool     `json:"gdb_stub"`
	// TPM lists the TPM types VMs can be created with.
	TPM []string `json:"tpm"`
	// Architectures maps each guest architecture the host runs to how:
	// "hardware" or "emulated".
	Architectures map[string]string `json:"architectures"`
	// Hypervisors maps each architecture to the hypervisors that can run it
	// and how, for choosing one with --hypervisor.
	Hypervisors map[string]map[string]string `json:"hypervisors"`
	// Limits are the vCPU and memory defaults and limits for VMs.
	Limits Limits `json:"limits"`
	// Network is what --network can ask for, for the caller.
	Network Network `json:"network"`
}

// Network describes the VM networks a caller may choose: always "lab", and
// "outbound" when the host offers it and the caller is allowed.
type Network struct {
	Modes    []string        `json:"modes"`
	Outbound OutboundNetwork `json:"outbound"`
}

// OutboundNetwork is the host's outbound mode and the caller's access to it.
type OutboundNetwork struct {
	Mode    string `json:"mode"`
	Allowed bool   `json:"allowed"`
	// HostBlocked is the administrator's statement that slirp guests can't
	// reach the host's own services.
	HostBlocked bool `json:"host_blocked,omitempty"`
}

// Limits are the administrator's VM defaults and limits; a zero or empty
// limit is unset. VMMMaxCPUs is bhyve's hw.vmm.maxcpu, when known.
type Limits struct {
	DefaultCPUs      uint16 `json:"default_cpus"`
	DefaultMemory    string `json:"default_memory"`
	MaxCPUs          uint16 `json:"max_cpus,omitempty"`
	MaxMemory        string `json:"max_memory,omitempty"`
	MaxRunningMemory string `json:"max_running_memory,omitempty"`
	VMMMaxCPUs       uint16 `json:"vmm_max_cpus,omitempty"`
	// MaxDataDisks is 0 when data disks are disabled.
	MaxDataDisks     uint16 `json:"max_data_disks"`
	MaxDataDiskSize  string `json:"max_data_disk_size,omitempty"`
	MaxDataDiskTotal string `json:"max_data_disk_total,omitempty"`
}

// Doctor is the data of a host_doctor response.
type Doctor struct {
	Checks       []DoctorCheck `json:"checks"`
	Capabilities Capabilities  `json:"capabilities"`
}

// Run states: whose a collected run is.
const (
	// RunCurrent is a run of the existing VM of its name.
	RunCurrent = "current"
	// RunReplaced is a run of a destroyed VM whose name a newer VM took;
	// that VM never analyzes it.
	RunReplaced = "replaced"
	// RunOrphaned is a run of a VM that no longer exists.
	RunOrphaned = "orphaned"
)

// Analysis results of a run, in Run.Analysis.
const (
	AnalysisConclusive   = "conclusive"
	AnalysisInconclusive = "inconclusive"
)

// Run describes one collected run directory.
type Run struct {
	Name        string `json:"name"`
	VM          string `json:"vm"`
	State       string `json:"state"`
	CollectedAt uint64 `json:"collected_at"`
	// Bytes is the size of the run directory's files.
	Bytes uint64 `json:"bytes"`
	// Dump reports a verified, extracted core.
	Dump bool `json:"dump"`
	// Analysis is "conclusive" or "inconclusive" once analyzed.
	Analysis string `json:"analysis,omitempty"`
	Method   string `json:"method,omitempty"`
	Kernel   string `json:"kernel,omitempty"`
	Owner    string `json:"owner,omitempty"`
}

// Runs is the data of run_list and run_remove: the runs selected, their
// total size, and the kernel-store bytes only they keep, which run_remove
// frees.
type Runs struct {
	Runs       []Run  `json:"runs"`
	Bytes      uint64 `json:"bytes"`
	StoreBytes uint64 `json:"store_bytes"`
}
