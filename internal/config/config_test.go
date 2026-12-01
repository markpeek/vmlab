package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	e := Name("linux-6.12.117-deb13-amd64")
	if e == nil || !strings.Contains(e.Error(), "lowercase letters, digits and '-'") || !strings.Contains(e.Error(), `"linux-6-12-117-deb13-amd64"`) {
		t.Fatal(e)
	}
	if e = Name("..."); e == nil || strings.Contains(e.Error(), "for example") {
		t.Fatal(e)
	}
}
func TestValidation(t *testing.T) {
	for _, s := range []string{"../vm", "VM", "vm/name", "-vm", "vm-", "", "a\x00"} {
		if Name(s) == nil {
			t.Errorf("accepted name %q", s)
		}
	}
	if e := Name("driver-repro-2"); e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"/tank/lab", "tank//lab", "tank/../lab", "tank/lab@snap", ""} {
		if Dataset(s) == nil {
			t.Errorf("accepted dataset %q", s)
		}
	}
	if e := Dataset("tank/vmlab"); e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"192.0.2.0/31", "not-an-address/24", "::/24"} {
		if _, e := CIDR(s); e == nil {
			t.Errorf("accepted CIDR %q", s)
		}
	}
	if _, e := CIDR("192.0.2.0/24"); e != nil {
		t.Fatal(e)
	}
	c := Default()
	c.Normalize()
	if e := c.Validate(); e != nil {
		t.Fatal(e)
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
		if e := c.Validate(); e != nil {
			t.Errorf("%d %q %q: %v", c.MaxCPUs, c.MaxMemory, c.MaxRunningMemory, e)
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
	p := filepath.Join(t.TempDir(), "config.toml")
	if e := os.WriteFile(p, []byte("state_root = '/tmp/custom'\n"), 0600); e != nil {
		t.Fatal(e)
	}
	c, e := Load(p)
	if e != nil {
		t.Fatal(e)
	}
	if c.ArtifactRoot != "/tmp/custom/artifacts" {
		t.Fatal(c.ArtifactRoot)
	}
	if e = os.WriteFile(p, []byte("bridge = \"bridge99\"\ntypo = true\n\n[extra]\nmore = 1\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = Load(p); e == nil || strings.Contains(e.Error(), "removed") || !strings.Contains(e.Error(), "unknown setting: typo (line 2), extra (line 4)") {
		t.Fatal("accepted unknown setting", e)
	}
	if e = os.WriteFile(p, []byte("ssh_authorized_key = \"/k.pub\"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = Load(p); e == nil || !strings.Contains(e.Error(), "it is now ssh_authorized_keys") {
		t.Fatal(e)
	}
	if e = os.WriteFile(p, []byte("allowed_uplinks = []\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = Load(p); e == nil || !strings.Contains(e.Error(), "allowed_uplinks has been removed") || !strings.Contains(e.Error(), "delete the line") {
		t.Fatal(e)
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
	for _, proxy := range []string{"http://192.0.2.1:3128", "http://192.0.2.1:3128/"} {
		c := base
		c.GuestProxy = proxy
		if e := c.Validate(); e != nil {
			t.Fatal(proxy, e)
		}
		if c.ProxyURL() != "http://192.0.2.1:3128" || c.ProbeURL() != DefaultProxyProbe {
			t.Fatal(c.ProxyURL(), c.ProbeURL())
		}
	}
	for _, proxy := range []string{"http://192.0.2.5:3128", "https://192.0.2.1:3128", "http://192.0.2.1", "http://192.0.2.1:0", "http://u:p@192.0.2.1:3128", "http://192.0.2.1:3128/x", "http://proxy.example:3128", "http://192.0.2.1:3128?a=b"} {
		c := base
		c.GuestProxy = proxy
		if e := c.Validate(); e == nil || !strings.Contains(e.Error(), "http://192.0.2.1:PORT") {
			t.Error(proxy, e)
		}
	}
	c := base
	c.GuestProxyAptHTTP = true
	if c.Validate() == nil {
		t.Error("accepted guest_proxy_apt_http without guest_proxy")
	}
	c = base
	c.GuestProxy = "http://192.0.2.1:3128"
	c.GuestProxyProbe = "ftp://example"
	if c.Validate() == nil {
		t.Error("accepted ftp probe")
	}
	if got := base.NoProxy(); got != "localhost,127.0.0.1,::1,192.0.2.0/24" {
		t.Fatal(got)
	}
}

func TestSquidConfigMatchesLab(t *testing.T) {
	c := Default()
	c.Hypervisor = Bhyve
	c.Normalize()
	c.LabCIDR = "198.51.100.0/24"
	c.GuestProxy = "http://198.51.100.1:8080"
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
	for goos, paths := range map[string][]string{
		"freebsd": {"cache_dir ufs /var/squid/cache ", "access_log daemon:/var/log/squid/access.log"},
		"linux":   {"cache_dir ufs /var/spool/squid ", "access_log daemon:/var/log/squid/access.log"},
	} {
		got, e := SquidConfig(c, goos)
		if e != nil {
			t.Fatal(e)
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
	if e := off.Validate(); e != nil || off.ARM64QEMUBinary != "" {
		t.Fatal(off.ARM64QEMUBinary, e)
	}
	off.ARM64Firmware = "/x"
	if e := off.Validate(); e == nil || !strings.Contains(e.Error(), "allow_emulation") {
		t.Fatal(e)
	}
	on := base
	on.AllowEmulation = true
	on.Normalize()
	if e := on.Validate(); e != nil {
		t.Fatal(e)
	}
	on.ARM64QEMUBinary = "/tmp/qemu-system-aarch64"
	if e := on.Validate(); e == nil || !strings.Contains(e.Error(), "arm64_qemu_binary must be one of") {
		t.Fatal(e)
	}
	on.ARM64QEMUBinary, on.ARM64FirmwareVars = EmulatorPrograms[0], "relative"
	if e := on.Validate(); e == nil || !strings.Contains(e.Error(), "arm64_firmware_vars") {
		t.Fatal(e)
	}
}

func TestDataDiskLimits(t *testing.T) {
	c := Default()
	c.Normalize()
	if e := c.Validate(); e != nil || c.MaxDataDisks != 4 {
		t.Fatal(c.MaxDataDisks, e)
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
		if n, e := DiskSize(in); e != nil || n != want {
			t.Errorf("DiskSize(%q) = %d, %v", in, n, e)
		}
	}
}
