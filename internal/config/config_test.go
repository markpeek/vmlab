package config

import (
	"os"
	"path/filepath"
	"testing"
)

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
	if e := Dataset("tank/bhyve-lab"); e != nil {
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
	if e = os.WriteFile(p, []byte("typo = true\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = Load(p); e == nil {
		t.Fatal("accepted unknown setting")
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
