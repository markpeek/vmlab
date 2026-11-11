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
