// Package config defines administrator-owned policy and validates identifiers.
package config

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const DefaultSocket = "/var/run/bhyve-lab-go/control.sock"

type Config struct {
	HelperRoot         string   `toml:"helper_root"`
	SocketPath         string   `toml:"socket_path"`
	StateRoot          string   `toml:"state_root"`
	ArtifactRoot       string   `toml:"artifact_root"`
	ZFSRoot            string   `toml:"zfs_root"`
	StorageBackend     string   `toml:"storage_backend"`
	StorageRoot        string   `toml:"storage_root"`
	Bridge             string   `toml:"bridge"`
	LabCIDR            string   `toml:"lab_cidr"`
	Firmware           string   `toml:"firmware"`
	SSHAuthorizedKey   string   `toml:"ssh_authorized_key,omitempty"`
	DumpSize           string   `toml:"dump_size"`
	DefaultMemory      string   `toml:"default_memory"`
	DefaultCPUs        uint16   `toml:"default_cpus"`
	SocketGroup        string   `toml:"socket_group"`
	AllowedImportRoots []string `toml:"allowed_import_roots"`
	AllowedPassthrough []string `toml:"allowed_passthrough"`
	AllowedUplinks     []string `toml:"allowed_uplinks"`
	DryRun             bool     `toml:"dry_run"`
}

func Default() Config {
	return Config{HelperRoot: "/usr/local/libexec", SocketPath: DefaultSocket, StateRoot: "/var/db/bhyve-lab-go", ZFSRoot: "zroot/bhyve-lab-go", Bridge: "bridge99", LabCIDR: "192.0.2.0/24", Firmware: "/usr/local/share/edk2-bhyve/BHYVE_UEFI_CODE.fd", DumpSize: "4G", DefaultMemory: "2G", DefaultCPUs: 2, SocketGroup: "bhyvelab", AllowedImportRoots: []string{"/usr/obj", "/var/tmp/bhyve-lab-imports"}, AllowedPassthrough: []string{}, AllowedUplinks: []string{}}
}
func Load(path string) (Config, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return Config{}, e
	}
	c := Default()
	e = toml.NewDecoder(bytes.NewReader(b)).DisallowUnknownFields().Decode(&c)
	if e != nil {
		return c, e
	}
	c.Normalize()
	return c, c.Validate()
}
func (c *Config) Normalize() {
	if c.StorageBackend == "" {
		c.StorageBackend = "zfs"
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
var sizeRE = regexp.MustCompile(`^[1-9][0-9]*[kKmMgGtT]?$`)

func Name(s string) error {
	if len(s) > 48 || !nameRE.MatchString(s) {
		return fmt.Errorf("invalid name %q", s)
	}
	return nil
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
func PCI(s string) error {
	if !pciRE.MatchString(s) {
		return fmt.Errorf("invalid PCI selector %q", s)
	}
	return nil
}
func Size(s string) error {
	if !sizeRE.MatchString(s) {
		return fmt.Errorf("invalid size %q", s)
	}
	return nil
}
func CIDR(s string) (netip.Prefix, error) {
	p, e := netip.ParsePrefix(s)
	if e != nil || !p.Addr().Is4() || p.Bits() > 30 {
		return netip.Prefix{}, fmt.Errorf("lab_cidr must be IPv4 with prefix 30 or shorter")
	}
	return p.Masked(), nil
}
func (c Config) Validate() error {
	for key, p := range map[string]string{"helper_root": c.HelperRoot, "state_root": c.StateRoot, "artifact_root": c.ArtifactRoot, "socket_path": c.SocketPath, "firmware": c.Firmware} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "\x00\r\n") {
			return fmt.Errorf("%s must be an absolute path", key)
		}
	}
	switch c.StorageBackend {
	case "", "zfs":
		if e := Dataset(c.ZFSRoot); e != nil {
			return e
		}
	case "file":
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
	if _, e := CIDR(c.LabCIDR); e != nil {
		return e
	}
	if e := Interface(c.Bridge); e != nil {
		return e
	}
	for _, s := range c.AllowedUplinks {
		if e := Interface(s); e != nil {
			return e
		}
	}
	for _, s := range c.AllowedPassthrough {
		if e := PCI(s); e != nil {
			return e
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
	if c.SSHAuthorizedKey != "" && !filepath.IsAbs(c.SSHAuthorizedKey) {
		return fmt.Errorf("ssh_authorized_key must be absolute")
	}
	if e := Size(c.DumpSize); e != nil {
		return e
	}
	return Size(c.DefaultMemory)
}

// ResolveStorageRoots follows administrator-configured aliases once before
// file storage is used. Paths read from VM state must still match these roots
// exactly, and file storage rejects symlinks within their descendants.
func (c *Config) ResolveStorageRoots() error {
	if c.StorageBackend != "file" {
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
