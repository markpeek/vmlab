package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/model"
)

func TestNameErrorSuggestsValidName(t *testing.T) {
	for in, want := range map[string]string{
		"linux-6.12.117-deb13-amd64":   "linux-6-12-117-deb13-amd64",
		"My_VM":                        "my-vm",
		"-vm-":                         "vm",
		strings.Repeat("a", 47) + "-b": strings.Repeat("a", 47),
		"...":                          "",
	} {
		if got := SuggestName(in); got != want {
			t.Errorf("SuggestName(%q) = %q, want %q", in, got, want)
		}
		if want != "" && Name(want) != nil {
			t.Errorf("suggestion %q is invalid", want)
		}
	}
	err := Name("linux-6.12.117-deb13-amd64")
	if err == nil || !strings.Contains(err.Error(), "lowercase letters, digits and '-'") || !strings.Contains(err.Error(), `"linux-6-12-117-deb13-amd64"`) {
		t.Fatal(err)
	}
	if err = Name("..."); err == nil || strings.Contains(err.Error(), "for example") {
		t.Fatal(err)
	}
}
func TestValidation(t *testing.T) {
	for _, s := range []string{"../vm", "VM", "vm/name", "-vm", "vm-", "", "a\x00"} {
		if Name(s) == nil {
			t.Errorf("accepted name %q", s)
		}
	}
	if err := Name("driver-repro-2"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"/tank/lab", "tank//lab", "tank/../lab", "tank/lab@snap", ""} {
		if Dataset(s) == nil {
			t.Errorf("accepted dataset %q", s)
		}
	}
	if err := Dataset("tank/vmlab"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"192.0.2.0/31", "not-an-address/24", "::/24"} {
		if _, err := CIDR(s); err == nil {
			t.Errorf("accepted CIDR %q", s)
		}
	}
	if _, err := CIDR("192.0.2.0/24"); err != nil {
		t.Fatal(err)
	}
	c := Default()
	c.Normalize()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.DefaultCPUs = 0
	if c.Validate() == nil {
		t.Fatal("accepted zero CPUs")
	}
}

func TestResourceLimits(t *testing.T) {
	limited := func(cpus uint16, one, all string) Config {
		c := Default()
		c.Normalize()
		c.MaxCPUs, c.MaxMemory, c.MaxRunningMemory = cpus, one, all
		return c
	}
	for _, c := range []Config{limited(0, "", ""), limited(8, "16G", "48G"), limited(2, "2G", "2G"), limited(0, "", "64G")} {
		if err := c.Validate(); err != nil {
			t.Errorf("%d %q %q: %v", c.MaxCPUs, c.MaxMemory, c.MaxRunningMemory, err)
		}
	}
	for _, c := range []Config{
		limited(1, "", ""),       // below default_cpus 2
		limited(0, "1G", ""),     // below default_memory 2G
		limited(0, "", "1G"),     // below default_memory 2G
		limited(0, "32G", "16G"), // one VM over the total
		limited(0, "lots", ""),
		limited(0, "0", ""),
		limited(0, "16384", ""), // bhyve and QEMU read a bare number as megabytes
	} {
		if c.Validate() == nil {
			t.Errorf("accepted %d %q %q", c.MaxCPUs, c.MaxMemory, c.MaxRunningMemory)
		}
	}
}

func TestMemoryNeedsAUnit(t *testing.T) {
	c := Default()
	c.Normalize()
	c.DefaultMemory = "2048"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "needs a unit") {
		t.Fatal("accepted default_memory without a unit:", err)
	}
	for size, want := range map[string]uint64{"512M": 512 << 20, "2g": 2 << 30, "1T": 1 << 40} {
		if n, err := MemoryBytes(size); err != nil || n != want {
			t.Errorf("%s: %d %v", size, n, err)
		}
	}
	for _, size := range []string{"", "65536", "4096K", "4096k"} {
		if _, err := MemoryBytes(size); err == nil {
			t.Errorf("accepted %q", size)
		}
	}
}
func TestLoadDefaultsAndUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("state_root = '/tmp/custom'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.ArtifactRoot != "/tmp/custom/artifacts" {
		t.Fatal(c.ArtifactRoot)
	}
	if !c.InFile("state_root") || c.InFile("artifact_root") || c.InFile("lab_cidr") {
		t.Fatal("InFile should name only the settings the file sets")
	}
	if err = os.WriteFile(path, []byte("bridge = \"bridge99\"\ntypo = true\n\n[extra]\nmore = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(path); err == nil || strings.Contains(err.Error(), "removed") || !strings.Contains(err.Error(), "unknown setting: typo (line 2), extra (line 4)") {
		t.Fatal("accepted unknown setting", err)
	}
	if err = os.WriteFile(path, []byte("ssh_authorized_key = \"/k.pub\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(path); err == nil || !strings.Contains(err.Error(), "it is now ssh_authorized_keys") {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("allowed_uplinks = []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(path); err == nil || !strings.Contains(err.Error(), "allowed_uplinks has been removed") || !strings.Contains(err.Error(), "delete the line") {
		t.Fatal(err)
	}
}
func FuzzName(f *testing.F) {
	for _, s := range []string{"case-one", "../vm", "vm/name", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if Name(s) == nil && (len(s) == 0 || len(s) > 48) {
			t.Fatal("invalid accepted name")
		}
	})
}

func TestFileStorageConfiguration(t *testing.T) {
	c := Default()
	c.StorageBackend = "file"
	c.StateRoot = "/tmp/lab/state"
	c.SocketPath = "/tmp/lab/run/s"
	c.ZFSRoot = ""
	c.Normalize()
	if c.StorageRoot != "/tmp/lab/state/storage" {
		t.Fatal(c.StorageRoot)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", "/", "/tmp/lab/state", "/tmp/lab", "/tmp/lab/../storage", "/tmp/lab/comma,path", "/tmp/lab/space path", "/tmp/lab/tab\tpath"} {
		bad := c
		bad.StorageRoot = path
		if err := bad.Validate(); err == nil {
			t.Fatal("accepted storage root", path)
		}
	}
	c.StorageBackend = "unknown"
	if err := c.Validate(); err == nil {
		t.Fatal("accepted unknown backend")
	}
}

func TestFileRootAliasesResolveBeforePolicyChecks(t *testing.T) {
	top := t.TempDir()
	state := filepath.Join(top, "real-state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(top, "alias-state")
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	cfg.StorageBackend = "file"
	cfg.StateRoot = alias
	cfg.ArtifactRoot = ""
	cfg.SocketPath = filepath.Join(alias, "run", "s")
	cfg.Normalize()
	if err := cfg.ResolveStorageRoots(); err != nil {
		t.Fatal(err)
	}
	if cfg.StateRoot != state || cfg.StorageRoot != filepath.Join(state, "storage") || cfg.ArtifactRoot != filepath.Join(state, "artifacts") || cfg.SocketPath != filepath.Join(state, "run/s") {
		t.Fatal(cfg)
	}
	shares := filepath.Join(state, "shares")
	if err := os.Mkdir(shares, 0700); err != nil {
		t.Fatal(err)
	}
	sharedAlias := filepath.Join(top, "shared-alias")
	if err := os.Symlink(shares, sharedAlias); err != nil {
		t.Fatal(err)
	}
	cfg.StorageRoot = filepath.Join(sharedAlias, "unsafe-storage")
	if err := cfg.ResolveStorageRoots(); err == nil {
		t.Fatal("accepted storage beneath guest shares through alias")
	}
}

func TestGuestProxyValidation(t *testing.T) {
	base := Default()
	base.Hypervisor = Bhyve
	base.Normalize()
	for _, proxy := range []string{"http://10.231.0.1:3128", "http://10.231.0.1:3128/"} {
		c := base
		c.GuestProxy = proxy
		if err := c.Validate(); err != nil {
			t.Fatal(proxy, err)
		}
		if c.ProxyURL() != "http://10.231.0.1:3128" || c.ProbeURL() != DefaultProxyProbe {
			t.Fatal(c.ProxyURL(), c.ProbeURL())
		}
	}
	for _, proxy := range []string{"http://10.231.0.5:3128", "https://10.231.0.1:3128", "http://10.231.0.1", "http://10.231.0.1:0", "http://u:p@10.231.0.1:3128", "http://10.231.0.1:3128/x", "http://proxy.example:3128", "http://10.231.0.1:3128?a=b"} {
		c := base
		c.GuestProxy = proxy
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "http://10.231.0.1:PORT") {
			t.Error(proxy, err)
		}
	}
	c := base
	c.GuestProxyAptHTTP = true
	if c.Validate() == nil {
		t.Error("accepted guest_proxy_apt_http without guest_proxy")
	}
	c = base
	c.GuestProxy = "http://10.231.0.1:3128"
	c.GuestProxyProbe = "ftp://example"
	if c.Validate() == nil {
		t.Error("accepted ftp probe")
	}
	if got := base.NoProxy(); got != "localhost,127.0.0.1,::1,10.231.0.0/24" {
		t.Fatal(got)
	}
}

func TestSquidConfigMatchesLab(t *testing.T) {
	c := Default()
	c.Hypervisor = Bhyve
	c.Normalize()
	c.LabCIDR = "198.51.100.0/24"
	c.GuestProxy = "http://198.51.100.1:8080"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for goos, paths := range map[string][]string{
		"freebsd": {"cache_dir ufs /var/squid/cache ", "access_log daemon:/var/log/squid/access.log"},
		"linux":   {"cache_dir ufs /var/spool/squid ", "access_log daemon:/var/log/squid/access.log"},
	} {
		got, err := SquidConfig(c, goos)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range append(paths, "\nhttp_port 198.51.100.1:8080\n", "\nacl lab src 198.51.100.0/24\n", `acl allowed dstdomain -n "/usr/local/etc/vmlab-squid-domains.txt"`, "\nhttp_access allow lab allowed\nhttp_access deny all\n", "100% 129600\n") {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q in\n%s", goos, want, got)
			}
		}
		if strings.Contains(got, "%!") {
			t.Fatal(got)
		}
	}
	c.GuestProxy = ""
	if got, _ := SquidConfig(c, "freebsd"); !strings.Contains(got, "http_port 198.51.100.1:3128\n") {
		t.Fatal(got)
	}
}

func TestEmulationSettings(t *testing.T) {
	base := Default()
	base.Hypervisor = Bhyve
	off := base
	off.Normalize()
	if err := off.Validate(); err != nil || off.ARM64QEMUBinary != "" {
		t.Fatal(off.ARM64QEMUBinary, err)
	}
	off.ARM64Firmware = "/x"
	if err := off.Validate(); err == nil || !strings.Contains(err.Error(), "allow_emulation") {
		t.Fatal(err)
	}
	on := base
	on.AllowEmulation = true
	on.Normalize()
	if err := on.Validate(); err != nil {
		t.Fatal(err)
	}
	on.ARM64QEMUBinary = "/tmp/qemu-system-aarch64"
	if err := on.Validate(); err == nil || !strings.Contains(err.Error(), "arm64_qemu_binary must be one of") {
		t.Fatal(err)
	}
	on.ARM64QEMUBinary, on.ARM64FirmwareVars = EmulatorPrograms[model.ARM64][0], "relative"
	if err := on.Validate(); err == nil || !strings.Contains(err.Error(), "arm64_firmware_vars") {
		t.Fatal(err)
	}
	// amd64 is emulated with its own emulator, which arm64 can't borrow.
	on = base
	on.AllowEmulation = true
	on.Normalize()
	if e := on.Emulator(model.AMD64); !slices.Contains(EmulatorPrograms[model.AMD64], e.Binary) || !strings.HasSuffix(e.FirmwareVars, "vars.fd") && !strings.HasSuffix(e.FirmwareVars, "VARS_4M.fd") {
		t.Fatalf("%+v", e)
	}
	on.ARM64QEMUBinary = on.AMD64QEMUBinary
	if err := on.Validate(); err == nil || !strings.Contains(err.Error(), "arm64_qemu_binary must be one of") {
		t.Fatal(err)
	}
	off = base
	off.Normalize()
	off.AMD64QEMUBinary = EmulatorPrograms[model.AMD64][0]
	if err := off.Validate(); err == nil || !strings.Contains(err.Error(), "amd64_qemu_binary, amd64_firmware and amd64_firmware_vars need allow_emulation") {
		t.Fatal(err)
	}
	// emulated_9p defaults to mapped-xattr, takes passthrough, and needs
	// allow_emulation.
	on.Emulated9P = ""
	if on.Normalize(); on.Emulated9P != MappedXattr {
		t.Fatal(on.Emulated9P)
	}
	on.ARM64QEMUBinary = EmulatorPrograms[model.ARM64][0]
	on.ARM64FirmwareVars = "/vars.fd"
	for value, ok := range map[string]bool{Passthrough: true, MappedXattr: true, "none": false} {
		on.Emulated9P = value
		if err := on.Validate(); (err == nil) != ok {
			t.Error(value, err)
		}
	}
	off.AMD64QEMUBinary, off.Emulated9P = "", Passthrough
	if err := off.Validate(); err == nil || !strings.Contains(err.Error(), "emulated_9p needs allow_emulation") {
		t.Fatal(err)
	}
	if e := base.Emulator(model.I386); e != (Emulator{}) {
		t.Fatalf("%+v", e)
	}
}

func TestDataDiskLimits(t *testing.T) {
	c := Default()
	c.Normalize()
	if err := c.Validate(); err != nil || c.MaxDataDisks != 4 {
		t.Fatal(c.MaxDataDisks, err)
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.MaxDataDisks = 6 },
		func(c *Config) { c.MaxDataDiskSize = "1000" },
		func(c *Config) { c.MaxDataDiskTotal = "0G" },
		func(c *Config) { c.MaxDataDiskSize, c.MaxDataDiskTotal = "100G", "50G" },
	} {
		bad := c
		change(&bad)
		if bad.Validate() == nil {
			t.Errorf("accepted %d %q %q", bad.MaxDataDisks, bad.MaxDataDiskSize, bad.MaxDataDiskTotal)
		}
	}
	for in, want := range map[string]uint64{"512M": 512 << 20, "50G": 50 << 30, "1T": 1 << 40} {
		if n, err := DiskSize(in); err != nil || n != want {
			t.Errorf("DiskSize(%q) = %d, %v", in, n, err)
		}
	}
}

func TestOutboundSettings(t *testing.T) {
	c := Default()
	c.Hypervisor = Bhyve
	c.Normalize()
	if err := c.Validate(); err != nil || c.Outbound != OutboundNone || !c.OutboundPackageProxy {
		t.Fatal(c.Outbound, c.OutboundPackageProxy, err)
	}
	c.Outbound = OutboundSlirp
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode, bridge, want string
	}{
		{"nat", "", "outbound must be"},
		{OutboundBridge, "", "needs outbound_bridge"},
		{OutboundBridge, "bridge 1", "invalid interface"},
		{OutboundBridge, c.Bridge, "must not be the lab bridge"},
	} {
		bad := c
		bad.Outbound, bad.OutboundBridge = tc.mode, tc.bridge
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %q: %v", tc.mode, tc.bridge, err)
		}
	}
	qemu := Default()
	qemu.Hypervisor = QEMU
	qemu.Normalize()
	qemu.Outbound = OutboundSlirp
	if err := qemu.Validate(); err == nil || !strings.Contains(err.Error(), "FreeBSD host with bhyve") {
		t.Fatal(err)
	}
	// Bridge mode works on either hypervisor.
	for _, bridged := range []Config{c, qemu} {
		bridged.Outbound, bridged.OutboundBridge = OutboundBridge, "bridge1"
		if err := bridged.Validate(); err != nil {
			t.Errorf("%s: %v", bridged.Hypervisor, err)
		}
	}
}

// VM addresses start at .10, so lab_cidr needs a /28 or shorter.
func TestLabCIDRLeavesRoomForVMs(t *testing.T) {
	for cidr, ok := range map[string]bool{"10.231.0.0/24": true, "10.231.0.0/28": true, "10.231.0.0/29": false, "10.231.0.0/30": false, "::1/64": false} {
		if _, err := CIDR(cidr); (err == nil) != ok {
			t.Errorf("%s: %v", cidr, err)
		}
	}
}
