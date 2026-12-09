package upgrade

import (
	"os"
	"path/filepath"
	"testing"

	"vmlab/internal/config"
)

// load writes text as vmlab.toml under a temporary state_root and loads it.
func load(t *testing.T, text string) config.Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "vmlab.toml")
	if err := os.WriteFile(path, []byte("state_root = \""+dir+"\"\n"+text), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSnapshotRoundTripHasNoChanges(t *testing.T) {
	cfg := load(t, "outbound_allow = [\"group:wheel\"]\n")
	if _, found, err := Load(cfg); found || err != nil {
		t.Fatal("found a snapshot before one was saved", err)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	old, found, err := Load(cfg)
	if !found || err != nil {
		t.Fatal(found, err)
	}
	if old.Generation != Generation {
		t.Fatal(old.Generation)
	}
	cur, err := Capture(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The saved file is indented, so the list is compared by value.
	if changes := Diff(old, cur); len(changes) != 0 {
		t.Fatalf("%+v", changes)
	}
	if !old.Settings["outbound_allow"].FromFile || old.Settings["lab_cidr"].FromFile {
		t.Fatal("FromFile should follow vmlab.toml")
	}
}

func TestDiffNamesChangedDefaultsAndNewSettings(t *testing.T) {
	cfg := load(t, "bridge = \"bridge7\"\n")
	cur, err := Capture(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old, err := Capture(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The earlier release had another lab_cidr default and no max_cpus.
	old.Settings["lab_cidr"] = Setting{Value: []byte(`"192.0.2.0/24"`)}
	delete(old.Settings, "max_cpus")
	old.Settings["retired"] = Setting{Value: []byte(`true`)}
	changes := Diff(old, cur)
	if len(changes) != 2 {
		t.Fatalf("%+v", changes)
	}
	cidr, cpus := changes[0], changes[1]
	if cidr.Key != "lab_cidr" || cidr.Added || Show(cidr.Old.Value) != `"192.0.2.0/24"` || Show(cidr.New.Value) != `"10.231.0.0/24"` || cidr.New.FromFile {
		t.Fatalf("%+v", cidr)
	}
	if cpus.Key != "max_cpus" || !cpus.Added || Show(cpus.New.Value) != "0" {
		t.Fatalf("%+v", cpus)
	}
}

// Values are recorded as vmlab.toml writes them, without JSON's HTML
// escapes.
func TestCaptureKeepsAmpersands(t *testing.T) {
	cfg := config.Default()
	cfg.GuestProxy = "http://proxy/?a&b<c>"
	snap, err := Capture(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := Show(snap.Settings["guest_proxy"].Value); got != `"http://proxy/?a&b<c>"` {
		t.Fatal(got)
	}
}
