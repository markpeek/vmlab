package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"vmlab/internal/model"
)

func TestVersionsAndAtomicReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	tmpl := model.Template{Record: model.NewRecord(), Name: "old"}
	if err := Write(path, tmpl); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, map[string]any{"name": "bad"}); err == nil {
		t.Fatal("unversioned write succeeded")
	}
	var got model.Template
	if err := Read(path, &got); err != nil || got.Name != "old" {
		t.Fatalf("%+v %v", got, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if err := Write(path, tmpl); err != nil {
					t.Error(err)
				}
				var r model.Template
				if err := Read(path, &r); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	for _, body := range []string{`{"name":"legacy"}`, `{"schema_version":4}`, `{`} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Read(path, &got); err == nil {
			t.Fatal("read unsupported state")
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != body {
			t.Fatal("rejected state modified")
		}
	}
}
func TestReadsVersionOneRecordsWithDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "vm.json")
	if err := os.WriteFile(p, []byte(`{"schema_version":1,"name":"old","tap":"tap0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var vm model.VM
	if err := Read(p, &vm); err != nil {
		t.Fatal(err)
	}
	if vm.SchemaVersion != model.SchemaVersion || vm.GuestOS() != model.FreeBSD || vm.Hypervisor() != "bhyve" || vm.Provisioning() != model.ProvisionMount {
		t.Fatalf("%+v", vm)
	}
	if err := Write(p, vm); err != nil {
		t.Fatal("upgraded record not writable:", err)
	}
}
func TestFailedWriteLeavesDestination(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "record")
	if err := os.Mkdir(p, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Write(p, model.NewRecord()); err == nil {
		t.Fatal("replaced directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary file leaked: %v %v", entries, err)
	}
}
