// Package config defines administrator-owned policy and validates identifiers.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"vmlab/internal/model"
)

const DefaultSocket = "/var/run/vmlab/control.sock"

// Outbound network modes.
const (
	OutboundBridge = "bridge"
	OutboundNone   = "none"
	OutboundSlirp  = "slirp"
)

// DefaultLabCIDR is outside the ranges FreeBSD's network tests configure,
// slirp's 10.0.2.0/24, and common home, container and cloud networks.
const DefaultLabCIDR = "10.231.0.0/24"

// Storage backends. ZFS keeps templates and VM disks as datasets and zvols;
// file keeps them as image files under storage_root.
const (
	StorageFile = "file"
	StorageZFS  = "zfs"
)

// Hypervisors. Each implies its host platform: bhyve runs on FreeBSD with
// ifconfig, mdconfig and procstat; qemu runs on Linux/KVM with iproute2,
// losetup and /proc.
const (
	Bhyve = "bhyve"
	QEMU  = "qemu"
)

// QEMU 9P security models for emulated VMs' shares (emulated_9p).
// MappedXattr keeps the guest's owners and modes in user.virtfs.* extended
// attributes; Passthrough applies them to the host files, as bhyve's lib9p
// does, but needs a QEMU that sets modes without /proc/self/fd on FreeBSD.
const (
	MappedXattr = "mapped-xattr"
	Passthrough = "passthrough"
)

// Default firmware for each hypervisor.
const (
	BhyveFirmware = "/usr/local/share/edk2-bhyve/BHYVE_UEFI_CODE.fd"
	// BhyveFirmwareVars is the template each VM's UEFI variable store
	// starts from, so boot entries persist across starts.
	BhyveFirmwareVars = "/usr/local/share/edk2-bhyve/BHYVE_UEFI_VARS.fd"
	OVMFCode          = "/usr/share/OVMF/OVMF_CODE_4M.fd"
	OVMFVars          = "/usr/share/OVMF/OVMF_VARS_4M.fd"
	DefaultQEMU       = "/usr/bin/qemu-system-x86_64"
	DefaultKGDB       = "/usr/local/bin/kgdb"
	DefaultCrash      = "/usr/bin/crash"
	DefaultLinuxGDB   = "/usr/bin/gdb"
	defaultDumpSize   = "4G"
	defaultGuestCPUs  = 2
)

// QEMUPrograms are the only QEMU binaries the supervisor executes.
var QEMUPrograms = []string{"/usr/bin/qemu-system-x86_64", "/usr/local/bin/qemu-system-x86_64", "/usr/libexec/qemu-kvm"}

// SwtpmPrograms are the only software TPM binaries the supervisor executes:
// the FreeBSD package's and the Linux distributions' locations.
var SwtpmPrograms = []string{"/usr/local/bin/swtpm", "/usr/bin/swtpm"}

// EmulatorPrograms are the only emulators the supervisor executes, for each
// architecture QEMU emulates: the FreeBSD package's location, then the Linux
// distributions'.
var EmulatorPrograms = map[string][]string{
	model.AMD64: {"/usr/local/bin/qemu-system-x86_64", "/usr/bin/qemu-system-x86_64"},
	model.ARM64: {"/usr/local/bin/qemu-system-aarch64", "/usr/bin/qemu-system-aarch64"},
}

// emulatorFirmware are the default UEFI code and variable store of each
// emulated architecture, on FreeBSD and on Linux hosts. QEMU's own firmware
// description pairs edk2-x86_64-code.fd with edk2-i386-vars.fd.
var emulatorFirmware = map[string][2][2]string{
	model.AMD64: {
		{"/usr/local/share/qemu/edk2-x86_64-code.fd", "/usr/local/share/qemu/edk2-i386-vars.fd"},
		{OVMFCode, OVMFVars},
	},
	model.ARM64: {
		{"/usr/local/share/qemu/edk2-aarch64-code.fd", "/usr/local/share/qemu/edk2-arm-vars.fd"},
		{"/usr/share/AAVMF/AAVMF_CODE.fd", "/usr/share/AAVMF/AAVMF_VARS.fd"},
	},
}

// DefaultHypervisor is the hypervisor native to the build platform.
func DefaultHypervisor() string {
	if runtime.GOOS == "linux" {
		return QEMU
	}
	return Bhyve
}

type Config struct {
	// Paths and the control socket.
	HelperRoot   string `toml:"helper_root"`
	SocketPath   string `toml:"socket_path"`
	SocketGroup  string `toml:"socket_group"`
	StateRoot    string `toml:"state_root"`
	ArtifactRoot string `toml:"artifact_root"`

	// Hypervisor and firmware.
	Hypervisor string `toml:"hypervisor"`
	Firmware   string `toml:"firmware"`
	// FirmwareVars is the UEFI variable store template copied for each VM;
	// empty on bhyve means the firmware keeps no variables (a combined
	// image such as BHYVE_UEFI.fd).
	FirmwareVars string `toml:"firmware_vars"`
	QEMUBinary   string `toml:"qemu_binary"`

	// Storage.
	StorageBackend string `toml:"storage_backend"`
	ZFSRoot        string `toml:"zfs_root"`
	StorageRoot    string `toml:"storage_root"`

	// Network.
	Bridge  string `toml:"bridge"`
	LabCIDR string `toml:"lab_cidr"`
	// Outbound gives VMs created with --network outbound a second NIC with
	// internet access: OutboundNone (the default), OutboundSlirp, or the
	// mode OutboundBridge, a tap on the bridge named by the OutboundBridge
	// field, which the administrator creates and serves with their own
	// DHCP, NAT and firewall.
	// OutboundAllow lists who may ask for it (user:, group:, uid:, gid:, or
	// "*"); empty means root only. OutboundHostBlocked is the
	// administrator's statement that a firewall keeps outbound guests from
	// the host's own services, which silences doctor's warning.
	// OutboundPackageProxy keeps outbound VMs' package managers on
	// guest_proxy, so packages stay cached.
	Outbound             string   `toml:"outbound"`
	OutboundBridge       string   `toml:"outbound_bridge"`
	OutboundAllow        []string `toml:"outbound_allow"`
	OutboundHostBlocked  bool     `toml:"outbound_host_blocked"`
	OutboundPackageProxy bool     `toml:"outbound_package_proxy"`

	// VM defaults and limits.
	DefaultMemory string `toml:"default_memory"`
	DefaultCPUs   uint16 `toml:"default_cpus"`
	DumpSize      string `toml:"dump_size"`
	// MaxCPUs and MaxMemory limit one VM, and MaxRunningMemory the memory
	// of all running VMs together. Unset means no limit.
	MaxCPUs          uint16 `toml:"max_cpus,omitempty"`
	MaxMemory        string `toml:"max_memory,omitempty"`
	MaxRunningMemory string `toml:"max_running_memory,omitempty"`
	// MaxDataDisks, MaxDataDiskSize and MaxDataDiskTotal limit the data
	// disks of one VM, each disk, and the declared size of every VM's data
	// disks together. MaxDataDisks 0 disables data disks; an empty size has
	// no limit.
	MaxDataDisks      uint16 `toml:"max_data_disks"`
	MaxDataDiskSize   string `toml:"max_data_disk_size,omitempty"`
	MaxDataDiskTotal  string `toml:"max_data_disk_total,omitempty"`
	SSHAuthorizedKeys string `toml:"ssh_authorized_keys,omitempty"`

	// What lab users may use.
	AllowedImportRoots []string `toml:"allowed_import_roots"`
	AllowedPassthrough []string `toml:"allowed_passthrough"`

	// Kernels.
	// GenerationsRetain is how many of a VM's newest generations are kept
	// besides its current and last-booted ones.
	GenerationsRetain int `toml:"generations_retain"`
	// BuildMaxBytes limits the files of one kernel, as a size like "4G".
	BuildMaxBytes string `toml:"build_max_bytes"`

	// Crash analysis and devices.
	KGDB  string `toml:"kgdb"`
	Crash string `toml:"crash"`
	Swtpm string `toml:"swtpm,omitempty"`

	// Guest package access.
	// GuestProxy is the HTTP proxy guests use for package downloads, on the
	// bridge address: http://GATEWAY:PORT. The administrator runs it.
	GuestProxy string `toml:"guest_proxy,omitempty"`
	// GuestProxyProbe is the http:// URL host doctor requests through
	// GuestProxy.
	GuestProxyProbe string `toml:"guest_proxy_probe,omitempty"`
	// GuestProxyAptHTTP switches Debian archive sources in Linux guests from
	// https to http so the proxy can cache them; apt still checks signatures.
	GuestProxyAptHTTP bool `toml:"guest_proxy_apt_http"`

	// Emulation.
	// AllowEmulation lets guests run under QEMU's software emulation, which
	// is not a security boundary: those of another architecture, and amd64
	// guests created with --hypervisor qemu on a bhyve host.
	AllowEmulation bool `toml:"allow_emulation"`
	// ARM64QEMUBinary, ARM64Firmware and ARM64FirmwareVars emulate arm64
	// guests, and the AMD64 settings amd64 guests; their defaults depend on
	// the host operating system.
	ARM64QEMUBinary   string `toml:"arm64_qemu_binary,omitempty"`
	ARM64Firmware     string `toml:"arm64_firmware,omitempty"`
	ARM64FirmwareVars string `toml:"arm64_firmware_vars,omitempty"`
	AMD64QEMUBinary   string `toml:"amd64_qemu_binary,omitempty"`
	AMD64Firmware     string `toml:"amd64_firmware,omitempty"`
	AMD64FirmwareVars string `toml:"amd64_firmware_vars,omitempty"`
	// Emulated9P is the QEMU 9P security model of emulated VMs' shares:
	// MappedXattr or Passthrough.
	Emulated9P string `toml:"emulated_9p,omitempty"`

	// Testing.
	DryRun bool `toml:"dry_run"`

	// inFile holds the settings vmlab.toml sets, as opposed to defaults.
	inFile map[string]bool
}

// InFile reports whether vmlab.toml sets key, rather than leaving it at its
// default.
func (c Config) InFile(key string) bool { return c.inFile[key] }

// Emulator is how QEMU emulates one guest architecture.
type Emulator struct {
	Binary, Firmware, FirmwareVars string
}

// emulators are the settings of each emulated architecture: its binary,
// firmware and variable store template.
func (c *Config) emulators() map[string][3]*string {
	return map[string][3]*string{
		model.AMD64: {&c.AMD64QEMUBinary, &c.AMD64Firmware, &c.AMD64FirmwareVars},
		model.ARM64: {&c.ARM64QEMUBinary, &c.ARM64Firmware, &c.ARM64FirmwareVars},
	}
}

// Emulator returns how QEMU emulates arch.
func (c Config) Emulator(arch string) Emulator {
	s, ok := c.emulators()[arch]
	if !ok {
		return Emulator{}
	}
	return Emulator{*s[0], *s[1], *s[2]}
}

// normalizeEmulation fills the emulator settings left unset.
func (c *Config) normalizeEmulation() {
	if !c.AllowEmulation {
		return
	}
	if c.Emulated9P == "" {
		c.Emulated9P = MappedXattr
	}
	host := 0
	if runtime.GOOS == "linux" {
		host = 1
	}
	for arch, s := range c.emulators() {
		for i, value := range []string{EmulatorPrograms[arch][host], emulatorFirmware[arch][host][0], emulatorFirmware[arch][host][1]} {
			if *s[i] == "" {
				*s[i] = value
			}
		}
	}
}

func (c Config) validateEmulation() error {
	switch {
	case !c.AllowEmulation && c.Emulated9P != "":
		return errors.New("emulated_9p needs allow_emulation = true")
	case c.AllowEmulation && c.Emulated9P != MappedXattr && c.Emulated9P != Passthrough:
		return fmt.Errorf("emulated_9p must be %s or %s", MappedXattr, Passthrough)
	}
	for _, arch := range model.Arches {
		settings, ok := c.emulators()[arch]
		if !ok {
			continue
		}
		if !c.AllowEmulation {
			if *settings[0] != "" || *settings[1] != "" || *settings[2] != "" {
				return fmt.Errorf("%[1]s_qemu_binary, %[1]s_firmware and %[1]s_firmware_vars need allow_emulation = true", arch)
			}
			continue
		}
		if !slices.Contains(EmulatorPrograms[arch], *settings[0]) {
			return fmt.Errorf("%s_qemu_binary must be one of %s", arch, strings.Join(EmulatorPrograms[arch], ", "))
		}
		for key, p := range map[string]string{arch + "_firmware": *settings[1], arch + "_firmware_vars": *settings[2]} {
			if !filepath.IsAbs(p) || strings.ContainsAny(p, "\x00\r\n") {
				return fmt.Errorf("%s must be an absolute path", key)
			}
		}
	}
	return nil
}

// DefaultProxyProbe is fetched by host doctor when guest_proxy_probe is unset.
const DefaultProxyProbe = "http://deb.debian.org/debian/"

// Gateway is the host's address on the lab bridge: the first address of
// lab_cidr.
func (c Config) Gateway() (netip.Addr, error) {
	p, err := CIDR(c.LabCIDR)
	if err != nil {
		return netip.Addr{}, err
	}
	return p.Addr().Next(), nil
}

// NoProxy lists the destinations guests reach directly rather than through
// guest_proxy.
func (c Config) NoProxy() string {
	list := "localhost,127.0.0.1,::1"
	if p, err := CIDR(c.LabCIDR); err == nil {
		list += "," + p.String()
	}
	return list
}

// validateGuestProxy requires http://GATEWAY:PORT, so a typing mistake can't
// point guests anywhere but the host's bridge address.
func (c Config) validateGuestProxy() error {
	if c.GuestProxy == "" {
		if c.GuestProxyProbe != "" || c.GuestProxyAptHTTP {
			return fmt.Errorf("guest_proxy_probe and guest_proxy_apt_http need guest_proxy")
		}
		return nil
	}
	gateway, err := c.Gateway()
	if err != nil {
		return err
	}
	u, err := url.Parse(c.GuestProxy)
	want := fmt.Sprintf("guest_proxy must be http://%s:PORT, the bridge address", gateway)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New(want)
	}
	host, port := u.Hostname(), u.Port()
	n, pe := strconv.ParseUint(port, 10, 16)
	if host != gateway.String() || pe != nil || n == 0 {
		return errors.New(want)
	}
	if c.GuestProxyProbe != "" {
		p, err := url.Parse(c.GuestProxyProbe)
		if err != nil || p.Scheme != "http" || p.Host == "" || p.User != nil {
			return fmt.Errorf("guest_proxy_probe must be an http:// URL")
		}
	}
	return nil
}

// ProxyURL is guest_proxy without a trailing slash, as guests are given it.
func (c Config) ProxyURL() string { return strings.TrimSuffix(c.GuestProxy, "/") }

// ProbeURL is the URL host doctor fetches through guest_proxy.
func (c Config) ProbeURL() string {
	if c.GuestProxyProbe != "" {
		return c.GuestProxyProbe
	}
	return DefaultProxyProbe
}

func Default() Config {
	return Config{
		HelperRoot:           "/usr/local/libexec",
		SocketPath:           DefaultSocket,
		SocketGroup:          "vmlab",
		StateRoot:            "/var/db/vmlab",
		ZFSRoot:              "zroot/vmlab",
		Bridge:               "bridge99",
		LabCIDR:              DefaultLabCIDR,
		Outbound:             OutboundNone,
		OutboundAllow:        []string{},
		OutboundPackageProxy: true,
		DefaultMemory:        "2G",
		DefaultCPUs:          defaultGuestCPUs,
		DumpSize:             defaultDumpSize,
		MaxDataDisks:         4,
		MaxDataDiskSize:      "64G",
		MaxDataDiskTotal:     "256G",
		AllowedImportRoots:   []string{"/usr/obj", "/var/tmp/vmlab-imports"},
		AllowedPassthrough:   []string{},
	}
}
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	return Parse(data)
}

// Parse reads data, the text of a vmlab.toml, as Load reads the file.
func Parse(data []byte) (Config, error) {
	c := Default()
	err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c)
	if err != nil {
		return c, removedSettingError(data, err)
	}
	var keys map[string]any
	if err = toml.Unmarshal(data, &keys); err != nil {
		return c, err
	}
	c.inFile = map[string]bool{}
	for key := range keys {
		c.inFile[key] = true
	}
	c.Normalize()
	return c, c.Validate()
}

// removedSettings are keys earlier releases accepted. A file that still has
// one fails with a message naming the fix rather than a bare unknown field.
var removedSettings = map[string]string{
	"allowed_uplinks":    "it was never used; delete the line",
	"ssh_authorized_key": "it is now ssh_authorized_keys, a file of one or more public keys; rename the line",
}

func removedSettingError(b []byte, cause error) error {
	var keys map[string]any
	if toml.Unmarshal(b, &keys) != nil {
		return cause
	}
	for key, fix := range removedSettings {
		if _, ok := keys[key]; ok {
			return fmt.Errorf("setting %s has been removed: %s", key, fix)
		}
	}
	return UnknownSettings(cause)
}

// UnknownSettings names the settings and lines behind a strict decoding
// error, which go-toml otherwise reports without them. Other errors are
// returned unchanged.
func UnknownSettings(err error) error {
	var strict *toml.StrictMissingError
	if !errors.As(err, &strict) {
		return err
	}
	unknown := []string{}
	for _, d := range strict.Errors {
		line, _ := d.Position()
		unknown = append(unknown, fmt.Sprintf("%s (line %d)", strings.Join(d.Key(), "."), line))
	}
	return fmt.Errorf("unknown setting: %s", strings.Join(unknown, ", "))
}

// Normalize fills settings whose defaults depend on other settings, such as
// the firmware and analyzers for the selected hypervisor.
func (c *Config) Normalize() {
	if c.Hypervisor == "" {
		c.Hypervisor = DefaultHypervisor()
	}
	if c.Outbound == "" {
		c.Outbound = OutboundNone
	}
	if c.Firmware == "" {
		c.Firmware = map[string]string{Bhyve: BhyveFirmware, QEMU: OVMFCode}[c.Hypervisor]
	}
	if c.Hypervisor == Bhyve && c.Firmware == BhyveFirmware && c.FirmwareVars == "" {
		c.FirmwareVars = BhyveFirmwareVars
	}
	if c.Hypervisor == QEMU {
		if c.FirmwareVars == "" {
			c.FirmwareVars = OVMFVars
		}
		if c.QEMUBinary == "" {
			c.QEMUBinary = DefaultQEMU
		}
	}
	if c.Swtpm == "" {
		c.Swtpm = SwtpmPrograms[0]
		if runtime.GOOS == "linux" {
			c.Swtpm = SwtpmPrograms[1]
		}
	}
	c.normalizeEmulation()
	if c.GenerationsRetain == 0 {
		c.GenerationsRetain = 5
	}
	if c.BuildMaxBytes == "" {
		c.BuildMaxBytes = "4G"
	}
	if c.KGDB == "" {
		c.KGDB = DefaultKGDB
	}
	if c.Crash == "" {
		c.Crash = DefaultCrash
	}
	if c.StorageBackend == "" {
		c.StorageBackend = StorageZFS
	}
	if c.StorageRoot == "" {
		c.StorageRoot = filepath.Join(c.StateRoot, "storage")
	}
	if c.ArtifactRoot == "" {
		c.ArtifactRoot = filepath.Join(c.StateRoot, "artifacts")
	}
}
func (c Config) RuntimeRoot() string                { return filepath.Dir(c.SocketPath) }
func (c Config) VMDataset(name string) string       { return c.ZFSRoot + "/vms/" + name }
func (c Config) TemplateDataset(name string) string { return c.ZFSRoot + "/templates/" + name }

var nameRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)
var datasetRE = regexp.MustCompile(`^[A-Za-z0-9_:.-]+(?:/[A-Za-z0-9_:.-]+)*$`)
var interfaceRE = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)
var groupRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
var pciRE = regexp.MustCompile(`^[A-Fa-f0-9]{1,4}[/:.][A-Fa-f0-9]{1,4}[/:.][A-Fa-f0-9]{1,4}$`)

// Linux PCI addresses as sysfs and vfio-pci name them: DDDD:BB:SS.F.
var linuxPCIRE = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[01][0-9a-f]\.[0-7]$`)
var sizeRE = regexp.MustCompile(`^[1-9][0-9]*[kKmMgGtT]?$`)

const maxNameLength = 48

// Name accepts the names of VMs, templates and kernels. A VM name is
// also a guest hostname and a ZFS dataset component.
func Name(s string) error {
	if len(s) > maxNameLength || !nameRE.MatchString(s) {
		msg := fmt.Sprintf("invalid name %q: use 1-%d lowercase letters, digits and '-', starting and ending with a letter or digit", s, maxNameLength)
		if fixed := SuggestName(s); fixed != "" && fixed != s {
			msg += fmt.Sprintf("; for example %q", fixed)
		}
		return errors.New(msg)
	}
	return nil
}

// SuggestName returns a valid name close to name, or "" when nothing of it is
// usable: letters are lowercased, every other run of invalid characters
// becomes one '-', and the result is trimmed to the length limit.
func SuggestName(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	out := b.String()
	if len(out) > maxNameLength {
		out = out[:maxNameLength]
	}
	return strings.TrimRight(out, "-")
}
func Dataset(s string) error {
	if !datasetRE.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("unsafe ZFS dataset %q", s)
	}
	return nil
}
func Interface(s string) error {
	if !interfaceRE.MatchString(s) {
		return fmt.Errorf("invalid interface %q", s)
	}
	return nil
}

// PCI validates a bhyve passthru selector (B/S/F, B:S:F or B.S.F).
func PCI(s string) error {
	if !pciRE.MatchString(s) {
		return fmt.Errorf("invalid PCI selector %q", s)
	}
	return nil
}

// LinuxPCI validates a full lowercase Linux PCI address for vfio-pci.
func LinuxPCI(s string) error {
	if !linuxPCIRE.MatchString(s) {
		return fmt.Errorf("invalid PCI address %q; use DDDD:BB:SS.F", s)
	}
	return nil
}

// PassthroughSelector validates a passthrough device for the hypervisor.
func PassthroughSelector(hypervisor, s string) error {
	if hypervisor == QEMU {
		return LinuxPCI(s)
	}
	return PCI(s)
}
func Size(s string) error {
	if !sizeRE.MatchString(s) {
		return fmt.Errorf("invalid size %q", s)
	}
	return nil
}

// SizeBytes is the number of bytes in a size such as "4G".
func SizeBytes(s string) (uint64, error) {
	if err := Size(s); err != nil {
		return 0, err
	}
	shift := map[byte]uint{'k': 10, 'm': 20, 'g': 30, 't': 40}[s[len(s)-1]|0x20]
	digits := s
	if shift > 0 {
		digits = s[:len(s)-1]
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || n > (1<<63)>>shift {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n << shift, nil
}

// MemoryBytes is the number of bytes in a VM memory size such as "2G". It
// needs a unit of M, G or T: bhyve and QEMU read a bare number as
// megabytes, which SizeBytes would count as bytes and so let a VM past
// the memory limits.
func MemoryBytes(s string) (uint64, error) {
	if s == "" || !strings.ContainsRune("mMgGtT", rune(s[len(s)-1])) {
		return 0, fmt.Errorf("memory %q needs a unit of M, G or T, such as 2G", s)
	}
	return SizeBytes(s)
}

// CIDR parses lab_cidr. VM addresses start at the subnet's 11th address,
// so a prefix longer than 28 would leave room for none.
func CIDR(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || !p.Addr().Is4() || p.Bits() > 28 {
		return netip.Prefix{}, fmt.Errorf("lab_cidr must be IPv4 with prefix 28 or shorter: VM addresses start at .10")
	}
	return p.Masked(), nil
}
func (c Config) Validate() error {
	if err := c.validateOutbound(); err != nil {
		return err
	}
	for key, p := range map[string]string{"helper_root": c.HelperRoot, "state_root": c.StateRoot, "artifact_root": c.ArtifactRoot, "socket_path": c.SocketPath, "firmware": c.Firmware, "kgdb": c.KGDB, "crash": c.Crash} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "\x00\r\n") {
			return fmt.Errorf("%s must be an absolute path", key)
		}
	}
	switch c.Hypervisor {
	case Bhyve:
		if c.QEMUBinary != "" {
			return fmt.Errorf("qemu_binary applies only to hypervisor = \"qemu\"")
		}
		if c.FirmwareVars != "" && (!filepath.IsAbs(c.FirmwareVars) || strings.ContainsAny(c.FirmwareVars, "\x00\r\n,")) {
			return fmt.Errorf("firmware_vars must be an absolute path without commas")
		}
	case QEMU:
		if !slices.Contains(QEMUPrograms, c.QEMUBinary) {
			return fmt.Errorf("qemu_binary must be one of %s", strings.Join(QEMUPrograms, ", "))
		}
		if !filepath.IsAbs(c.FirmwareVars) || strings.ContainsAny(c.FirmwareVars, "\x00\r\n") {
			return fmt.Errorf("firmware_vars must be an absolute path")
		}
	default:
		return fmt.Errorf("hypervisor must be bhyve or qemu")
	}
	if c.GenerationsRetain < 1 || c.GenerationsRetain > 1000 {
		return fmt.Errorf("generations_retain must be 1 to 1000")
	}
	if _, err := SizeBytes(c.BuildMaxBytes); err != nil {
		return fmt.Errorf("build_max_bytes: %w", err)
	}
	if err := c.validateEmulation(); err != nil {
		return err
	}
	if !slices.Contains(SwtpmPrograms, c.Swtpm) {
		return fmt.Errorf("swtpm must be one of %s", strings.Join(SwtpmPrograms, ", "))
	}
	// TPM state and socket paths are passed in comma-separated hypervisor
	// and swtpm options.
	for key, p := range map[string]string{"state_root": c.StateRoot, "socket_path": c.SocketPath} {
		if strings.Contains(p, ",") {
			return fmt.Errorf("%s must not contain a comma", key)
		}
	}
	switch c.StorageBackend {
	case "", StorageZFS:
		if err := Dataset(c.ZFSRoot); err != nil {
			return err
		}
	case StorageFile:
		if !filepath.IsAbs(c.StorageRoot) || filepath.Clean(c.StorageRoot) != c.StorageRoot || c.StorageRoot == "/" || strings.ContainsAny(c.StorageRoot, ", \t\x00\r\n") {
			return fmt.Errorf("storage_root must be a clean absolute directory path without commas, whitespace or control characters")
		}
		if strings.ContainsAny(c.ArtifactRoot, " \t\r\n") {
			return fmt.Errorf("file backend artifact_root must not contain whitespace")
		}
		shares := filepath.Join(c.StateRoot, "shares")
		if rel, err := filepath.Rel(shares, c.StorageRoot); err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../"))) {
			return fmt.Errorf("storage_root must not be inside guest shares")
		}
		for _, p := range []string{c.StateRoot, c.ArtifactRoot, c.RuntimeRoot()} {
			if rel, err := filepath.Rel(c.StorageRoot, p); err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../"))) {
				return fmt.Errorf("storage_root must not contain state, artifact or runtime directories")
			}
		}
	default:
		return fmt.Errorf("storage_backend must be zfs or file")
	}
	if c.DefaultCPUs == 0 {
		return fmt.Errorf("default_cpus must be positive")
	}
	if _, err := CIDR(c.LabCIDR); err != nil {
		return err
	}
	if err := Interface(c.Bridge); err != nil {
		return err
	}
	if err := c.validateGuestProxy(); err != nil {
		return err
	}
	for _, s := range c.AllowedPassthrough {
		if err := PassthroughSelector(c.Hypervisor, s); err != nil {
			return err
		}
	}
	if !groupRE.MatchString(c.SocketGroup) {
		return fmt.Errorf("invalid socket_group")
	}
	for _, p := range c.AllowedImportRoots {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("import root must be absolute")
		}
	}
	if c.SSHAuthorizedKeys != "" && !filepath.IsAbs(c.SSHAuthorizedKeys) {
		return fmt.Errorf("ssh_authorized_keys must be absolute")
	}
	if err := Size(c.DumpSize); err != nil {
		return err
	}
	return c.validateLimits()
}

// validateLimits checks the resource limits against each other and the
// defaults, so a VM created with the defaults can always start.
func (c Config) validateLimits() error {
	if c.MaxCPUs > 0 && c.DefaultCPUs > c.MaxCPUs {
		return fmt.Errorf("default_cpus %d exceeds max_cpus %d", c.DefaultCPUs, c.MaxCPUs)
	}
	memory, err := MemoryBytes(c.DefaultMemory)
	if err != nil {
		return fmt.Errorf("default_memory: %w", err)
	}
	for _, limit := range []struct{ key, value string }{{"max_memory", c.MaxMemory}, {"max_running_memory", c.MaxRunningMemory}} {
		if limit.value == "" {
			continue
		}
		n, err := MemoryBytes(limit.value)
		if err != nil || n == 0 {
			return fmt.Errorf("%s must be a positive size in M, G or T, such as 16G", limit.key)
		}
		if memory > n {
			return fmt.Errorf("default_memory %s exceeds %s %s", c.DefaultMemory, limit.key, limit.value)
		}
	}
	if c.MaxMemory != "" && c.MaxRunningMemory != "" {
		one, _ := MemoryBytes(c.MaxMemory)
		all, _ := MemoryBytes(c.MaxRunningMemory)
		if one > all {
			return fmt.Errorf("max_memory %s exceeds max_running_memory %s", c.MaxMemory, c.MaxRunningMemory)
		}
	}
	return c.validateDataDiskLimits()
}

// validateDataDiskLimits checks the data disk limits.
func (c Config) validateDataDiskLimits() error {
	if c.MaxDataDisks > model.MaxDataDisks {
		return fmt.Errorf("max_data_disks %d exceeds %d, the most a VM can have", c.MaxDataDisks, model.MaxDataDisks)
	}
	for _, limit := range []struct{ key, value string }{{"max_data_disk_size", c.MaxDataDiskSize}, {"max_data_disk_total", c.MaxDataDiskTotal}} {
		if limit.value == "" {
			continue
		}
		if _, err := DiskSize(limit.value); err != nil {
			return fmt.Errorf("%s: %w", limit.key, err)
		}
	}
	if c.MaxDataDiskSize != "" && c.MaxDataDiskTotal != "" {
		one, _ := SizeBytes(c.MaxDataDiskSize)
		all, _ := SizeBytes(c.MaxDataDiskTotal)
		if one > all {
			return fmt.Errorf("max_data_disk_size %s exceeds max_data_disk_total %s", c.MaxDataDiskSize, c.MaxDataDiskTotal)
		}
	}
	return nil
}

// DiskSize is the bytes in a data disk size: positive whole MiB, such as
// "512M" or "50G", so it suits a zvol's block size.
func DiskSize(s string) (uint64, error) {
	n, err := SizeBytes(s)
	if err != nil || n == 0 || n%(1<<20) != 0 {
		return 0, fmt.Errorf("disk size %q must be a whole number of MiB, such as 512M or 50G", s)
	}
	return n, nil
}

// ResolveStorageRoots follows administrator-configured aliases once before
// file storage is used. Paths read from VM state must still match these roots
// exactly, and file storage rejects symlinks within their descendants.
func (c *Config) ResolveStorageRoots() error {
	if c.StorageBackend != StorageFile {
		return nil
	}
	for _, root := range []*string{&c.StateRoot, &c.StorageRoot, &c.ArtifactRoot} {
		resolved, err := CanonicalPath(*root)
		if err != nil {
			return err
		}
		*root = resolved
	}
	runtime, err := CanonicalPath(c.RuntimeRoot())
	if err != nil {
		return err
	}
	c.SocketPath = filepath.Join(runtime, filepath.Base(c.SocketPath))
	return c.Validate()
}

// CanonicalPath resolves existing ancestors of an administrator-configured
// absolute path, even when its final directories have not been created yet.
func CanonicalPath(path string) (string, error) {
	current := filepath.Clean(path)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) || current == "/" {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = filepath.Dir(current)
	}
}

// validateOutbound checks the outbound network mode. Slirp needs bhyve's
// slirp helper; QEMU's slirp runs inside QEMU as root, where no firewall
// rule can tell it apart, so Linux hosts use bridge mode. Bridge mode needs
// the administrator's bridge, apart from the lab bridge. outbound_allow's
// names are resolved by the daemon, which reads the user database.
func (c Config) validateOutbound() error {
	switch c.Outbound {
	case OutboundBridge:
		if c.OutboundBridge == "" {
			return fmt.Errorf("outbound = \"bridge\" needs outbound_bridge, the bridge your DHCP and NAT serve")
		}
		if err := Interface(c.OutboundBridge); err != nil {
			return fmt.Errorf("outbound_bridge: %w", err)
		}
		if c.OutboundBridge == c.Bridge {
			return fmt.Errorf("outbound_bridge must not be the lab bridge %s", c.Bridge)
		}
	case OutboundNone:
	case OutboundSlirp:
		if c.Hypervisor != Bhyve {
			return fmt.Errorf("outbound = \"slirp\" needs a FreeBSD host with bhyve; use \"bridge\" on Linux hosts")
		}
	default:
		return fmt.Errorf("outbound must be %q, %q or %q", OutboundNone, OutboundSlirp, OutboundBridge)
	}
	return nil
}
