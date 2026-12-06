// Package model contains versioned durable lab records.
package model

// SchemaVersion 3 replaces symbol sets with kernels, which VMs name or follow
// from a build. Version 2 added guest operating systems, hypervisors and
// provisioning.
// Version 1 records remain readable: their absent fields mean a FreeBSD guest
// on bhyve, prepared by mounting its disk.
const SchemaVersion = 3

// MinSchemaVersion is the oldest record version that can still be read.
const MinSchemaVersion = 1

type Record struct {
	SchemaVersion int `json:"schema_version"`
}

func NewRecord() Record { return Record{SchemaVersion: SchemaVersion} }

// UpgradeRecord marks a record read from an older schema as current. Fields
// added since then are interpreted through defaults by their accessors.
func (r *Record) UpgradeRecord() { r.SchemaVersion = SchemaVersion }

// Guest operating systems.
const (
	FreeBSD = "freebsd"
	Linux   = "linux"
)

// Guest preparation modes. Mount edits a FreeBSD UFS root from the host and
// needs a FreeBSD host; seed attaches a generated configuration disk that the
// guest applies at boot, and works on any host.
const (
	ProvisionMount = "mount"
	ProvisionSeed  = "seed"
)

// VM networks. Every VM is on the lab network; an outbound VM also has a
// second NIC with internet access.
const (
	NetworkLab      = "lab"
	NetworkOutbound = "outbound"
)

// Root file systems of FreeBSD templates, from their partition types. Mount
// provisioning needs RootUFS.
const (
	RootUFS = "ufs"
	RootZFS = "zfs"
)

// Crash capture methods.
const (
	// DumpDisk is a FreeBSD kernel dump to the dedicated dump disk.
	DumpDisk = "dump-disk"
	// DumpGuestMemory is a QEMU dump-guest-memory of a panicked guest.
	DumpGuestMemory = "guest-memory"
	// DumpKdump is a Linux kdump vmcore written to the dump disk's filesystem.
	DumpKdump = "kdump"
)

// Architectures.
const (
	AMD64 = "amd64"
	ARM64 = "arm64"
	// I386 runs on amd64 hosts under bhyve, loaded by bhyveload: bhyve's
	// UEFI firmware is 64-bit and an i386 kernel can't boot from UEFI.
	I386 = "i386"
)

// Arches are the guest architectures vmlab knows.
var Arches = []string{AMD64, ARM64, I386}

func archOrDefault(s string) string {
	if s == "" {
		return AMD64
	}
	return s
}

func osOrDefault(s string) string {
	if s == "" {
		return FreeBSD
	}
	return s
}

// MaxDataDisks is how many data disks a VM can have: bhyve places them on
// the free functions of the dump disk's PCI slot.
const MaxDataDisks = 5

// DataDisk is one of a VM's data disks.
type DataDisk struct {
	Size string `json:"size"`
}

type Template struct {
	Record
	Name string `json:"name"`

	// The guest it holds.
	GuestOSName string `json:"guest_os,omitempty"`
	// ArchName is the guest architecture; absent means amd64.
	ArchName string `json:"arch,omitempty"`
	// RootFS is a FreeBSD template's root file system, RootUFS or RootZFS,
	// read from its GPT at import; empty when unknown, as for templates
	// imported before vmlab recorded it.
	RootFS string `json:"root_fs,omitempty"`
	// RootDevice is the Linux root= argument for direct kernel boot.
	RootDevice string `json:"root_device,omitempty"`
	// TPM is the TPM VMs created from this template get unless they ask
	// for none: TPMSwtpm or empty.
	TPM string `json:"tpm,omitempty"`

	// Where it came from.
	Source    string `json:"source"`
	Bytes     uint64 `json:"bytes"`
	CreatedAt uint64 `json:"created_at"`

	// Where it is stored.
	StorageBackend string `json:"storage_backend,omitempty"`
	Dataset        string `json:"dataset"`
	Snapshot       string `json:"snapshot"`
	Disk           string `json:"disk,omitempty"`
}

func (t Template) GuestOS() string { return osOrDefault(t.GuestOSName) }
func (t Template) Arch() string    { return archOrDefault(t.ArchName) }

// KernelFile is a file of a kernel, stored in the content store by its hash.
// Its fields' order is part of every kernel's manifest hash (manifestHash
// hashes their JSON), so never reorder, rename or retag them.
type KernelFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  uint64 `json:"bytes"`
	// Role is RoleExtra or RoleExtraDebug for an out-of-tree module; files
	// of the kernel's own tree have none, so a manifest made before roles
	// existed keeps its hash.
	Role string `json:"role,omitempty"`
}

// Roles of out-of-tree module files.
const (
	RoleExtra      = "extra"
	RoleExtraDebug = "extra-debug"
)

// Kernel is an immutable manifest of what a guest boots and is debugged
// with: a kernel, its modules and their debug files. A named kernel comes
// from kernel register or a pinned generation; a generation (VM set) comes
// from a VM's build.
type Kernel struct {
	Record
	// Name is the kernel's name, or VM#N for generation N of a VM.
	Name       string `json:"name"`
	VM         string `json:"vm,omitempty"`
	Generation uint32 `json:"generation,omitempty"`

	// What it is for.
	GuestOSName string `json:"guest_os,omitempty"`
	// ArchName is the architecture of the kernel; absent means amd64.
	ArchName string `json:"arch,omitempty"`
	// Release is the Linux kernel release (uname -r) of the modules.
	Release string `json:"release,omitempty"`

	// Where it came from.
	SourceKind string `json:"source_kind"`
	Source     string `json:"source"`
	// ModuleDirs are the out-of-tree module directories it was taken from.
	ModuleDirs []string `json:"module_dirs,omitempty"`
	CreatedAt  uint64   `json:"created_at"`

	// Its files.
	Files          []KernelFile `json:"files"`
	ManifestSHA256 string       `json:"manifest_sha256"`

	// Changed and NewBytes describe a generation against the one before it.
	Changed  []string `json:"changed,omitempty"`
	NewBytes uint64   `json:"new_bytes,omitempty"`
}

func (k Kernel) GuestOS() string { return osOrDefault(k.GuestOSName) }
func (k Kernel) Arch() string    { return archOrDefault(k.ArchName) }

// Build is a VM's link to a kernel build tree and out-of-tree modules.
type Build struct {
	Source     string   `json:"source"`
	ModuleDirs []string `json:"module_dirs,omitempty"`
	Kind       string   `json:"kind"`
}

// Boot is the kernel a VM last started with.
type Boot struct {
	Kernel   string `json:"kernel"`
	Manifest string `json:"manifest"`
	Release  string `json:"release,omitempty"`
}

type Phase string

const (
	Created   Phase = "created"
	Running   Phase = "running"
	Stopped   Phase = "stopped"
	Collected Phase = "collected"
)

type VM struct {
	Record
	Name string `json:"name"`
	// Owner is the user whose request created the VM, from the control
	// socket's peer credentials. VMs created before vmlab recorded it have
	// none.
	Owner      *Owner `json:"owner,omitempty"`
	Disposable bool   `json:"disposable"`
	CreatedAt  uint64 `json:"created_at"`

	// The guest and how it runs.
	Template       string `json:"template"`
	GuestOSName    string `json:"guest_os,omitempty"`
	HypervisorName string `json:"hypervisor,omitempty"`
	// ArchName is the guest architecture; absent means amd64. Emulated is
	// set when the VM runs without hardware virtualization.
	ArchName      string `json:"arch,omitempty"`
	Emulated      bool   `json:"emulated,omitempty"`
	ProvisionMode string `json:"provisioning,omitempty"`

	// What it boots.
	// Kernel is the named kernel the VM boots; Build, when set instead, is
	// the tree it follows, and Generation the generation it boots.
	Kernel     string `json:"kernel,omitempty"`
	Build      *Build `json:"build,omitempty"`
	Generation uint32 `json:"generation,omitempty"`
	Booted     *Boot  `json:"booted,omitempty"`
	KernelArgs string `json:"kernel_args,omitempty"`
	RootDevice string `json:"root_device,omitempty"`
	// GuestDebug installs the kernel's .debug files in the guest too.
	// Without it they stay on the host, where kgdb reads them.
	GuestDebug bool `json:"guest_debug,omitempty"`

	// Resources.
	CPUs   uint16 `json:"cpus"`
	Memory string `json:"memory"`

	// Disks and crash capture.
	StorageBackend string `json:"storage_backend,omitempty"`
	Dataset        string `json:"dataset"`
	Disk           string `json:"disk"`
	DumpDataset    string `json:"dump_dataset"`
	DumpDevice     string `json:"dump_device"`
	DumpMethod     string `json:"dump_method,omitempty"`
	// DataDisks are blank disks the guest owns, after the dump disk. The
	// host never reads them; their paths follow from the VM's name.
	DataDisks []DataDisk `json:"data_disks,omitempty"`

	// Seed provisioning: the seed and payload disks.
	Seed    string `json:"seed,omitempty"`
	Payload string `json:"payload,omitempty"`
	// PayloadManifest identifies the kernel delivered on the payload disk;
	// PayloadInstalled is the manifest a guest has already installed, so a
	// later start needs no installation reboot.
	PayloadManifest  string `json:"payload_manifest,omitempty"`
	PayloadInstalled string `json:"payload_installed,omitempty"`

	// Network and access. Network is NetworkLab (empty in records) or
	// NetworkOutbound, which adds a NIC with internet access.
	Network string `json:"network,omitempty"`
	Tap     string `json:"tap"`
	MAC     string `json:"mac,omitempty"`
	Address string `json:"address"`
	// PublicKey is the SSH public key of the user who created the VM, which
	// every start writes to the guest with the host's ssh_authorized_keys.
	PublicKey string `json:"public_key,omitempty"`
	// NoSSHKey, from vm create --no-ssh-key, leaves the guest's
	// authorized_keys alone while no key reaches it. Otherwise vmlab owns the
	// file and every start rewrites it, so a removed key is revoked.
	NoSSHKey bool `json:"no_ssh_key,omitempty"`

	// Devices.
	ConsoleUnit uint16   `json:"console_unit"`
	Passthrough []string `json:"passthrough"`
	Share9P     bool     `json:"share_9p"`
	GDBPort     *uint16  `json:"gdb_port"`
	// TPM is the VM's TPM 2.0: TPMSwtpm or empty for none. Its state
	// persists across starts and is destroyed with the VM.
	TPM string `json:"tpm,omitempty"`

	// Runtime state.
	Phase Phase   `json:"phase"`
	PID   *uint32 `json:"pid"`
	// GuestState is the hypervisor's view of a running guest, such as
	// "guest-panicked" for a QEMU guest paused by pvpanic.
	GuestState string  `json:"guest_state,omitempty"`
	StartedAt  *uint64 `json:"started_at"`
	StoppedAt  *uint64 `json:"stopped_at"`
	ExitStatus *int32  `json:"exit_status"`
	ExitReason string  `json:"exit_reason,omitempty"`
	// TPMDevice describes the TPM's files and process. It is reported by
	// status and never trusted from a stored record.
	TPMDevice *TPMDevice `json:"tpm_device,omitempty"`
	// PackageProxy is the proxy the guest's package managers use, or empty.
	// It is reported by status, following guest_proxy and
	// outbound_package_proxy, and never stored.
	PackageProxy string `json:"package_proxy,omitempty"`
	// Problem is why vm list couldn't load this VM's record; the other
	// fields are then empty. It is reported, never stored.
	Problem string `json:"problem,omitempty"`
}

// GuestPanicked is the GuestState of a QEMU guest paused by pvpanic.
const GuestPanicked = "guest-panicked"

// Owner identifies a user. User is the name UID had when it was recorded,
// kept so the record stays readable if the account is renamed or removed.
type Owner struct {
	UID  uint32 `json:"uid"`
	User string `json:"user,omitempty"`
}

// Kernel kinds: a build is a kernel build tree, such as
// /usr/obj/.../sys/GENERIC, and a bundle a directory of the kernel's files.
const (
	KernelKindBuild  = "build"
	KernelKindBundle = "bundle"
)

// TPM types. A swtpm TPM is a software TPM process per VM run.
const TPMSwtpm = "swtpm"

// TPMNone, in a request, asks for no TPM even when the template has one.
const TPMNone = "none"

// TPMDevice is the reported state of a VM's TPM.
type TPMDevice struct {
	Type     string  `json:"type"`
	StateDir string  `json:"state_dir"`
	Socket   string  `json:"socket"`
	Log      string  `json:"log"`
	PID      *uint32 `json:"pid"`
	// Exited is set when the TPM process ended while the hypervisor ran.
	Exited bool `json:"exited,omitempty"`
}

func (v VM) ConsoleHost() string  { return consoleDevice(v.ConsoleUnit, "B") }
func (v VM) ConsoleGuest() string { return consoleDevice(v.ConsoleUnit, "A") }
func (v VM) GuestOS() string      { return osOrDefault(v.GuestOSName) }
func (v VM) Arch() string         { return archOrDefault(v.ArchName) }
func (v VM) Hypervisor() string {
	if v.HypervisorName == "" {
		return "bhyve"
	}
	return v.HypervisorName
}
func (v VM) DumpMethodName() string {
	if v.DumpMethod == "" {
		return DumpDisk
	}
	return v.DumpMethod
}
func (v VM) Provisioning() string {
	if v.ProvisionMode == "" {
		return ProvisionMount
	}
	return v.ProvisionMode
}

type ExitRecord struct {
	Record
	ExitStatus *int32 `json:"exit_status"`
	Signal     *int32 `json:"signal"`
	StoppedAt  uint64 `json:"stopped_at"`
	// Reason is the portable cause of the exit: poweroff, reboot, halt,
	// crash, panic, forced, signal or error.
	Reason string `json:"reason,omitempty"`
	// Reboots is the number of allowed provisioning reboots the guest made.
	Reboots int `json:"reboots,omitempty"`
	// FirmwareResets is the number of unmarked resets allowed while a new
	// UEFI variable store got its boot entries.
	FirmwareResets int `json:"firmware_resets,omitempty"`
}

// Exit reasons.
const (
	ExitPoweroff = "poweroff"
	ExitReboot   = "reboot"
	ExitHalt     = "halt"
	ExitCrash    = "crash"
	ExitPanic    = "panic"
	ExitForced   = "forced"
	ExitSignal   = "signal"
	ExitSuspend  = "suspend"
	ExitError    = "error"
	// ExitTPM means the VM's TPM process didn't start, or ended first; bhyve
	// exits with an error at the guest's next TPM command.
	ExitTPM = "tpm-exited"
)

// BhyveExitReason maps bhyve(8) exit statuses to portable reasons.
func BhyveExitReason(status int32) string {
	switch status {
	case 0:
		return ExitReboot
	case 1:
		return ExitPoweroff
	case 2:
		return ExitHalt
	case 3:
		return ExitCrash
	case 5:
		return ExitSuspend
	}
	return ExitError
}

type AnalysisModule struct {
	Source       string `json:"source"`
	DebugSource  string `json:"debug_source"`
	Module       string `json:"module"`
	Debug        string `json:"debug"`
	ModuleSHA256 string `json:"module_sha256"`
	DebugSHA256  string `json:"debug_sha256"`
}
