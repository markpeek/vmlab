package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"vmlab/internal/model"
)

func TestVersionsAndAtomicReplacement(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	v := model.Template{Record: model.NewRecord(), Name: "old"}
	if e := Write(p, v); e != nil {
		t.Fatal(e)
	}
	if e := Write(p, map[string]any{"name": "bad"}); e == nil {
		t.Fatal("unversioned write succeeded")
	}
	var got model.Template
	if e := Read(p, &got); e != nil || got.Name != "old" {
		t.Fatalf("%+v %v", got, e)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if e := Write(p, v); e != nil {
					t.Error(e)
				}
				var r model.Template
				if e := Read(p, &r); e != nil {
					t.Error(e)
				}
			}
		}()
	}
	wg.Wait()
	for _, body := range []string{`{"name":"legacy"}`, `{"schema_version":4}`, `{`} {
		if e := os.WriteFile(p, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
		if e := Read(p, &got); e == nil {
			t.Fatal("read unsupported state")
		}
		b, e := os.ReadFile(p)
		if e != nil || string(b) != body {
			t.Fatal("rejected state modified")
		}
	}
}
func TestReadsVersionOneRecordsWithDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "vm.json")
	if e := os.WriteFile(p, []byte(`{"schema_version":1,"name":"old","tap":"tap0"}`), 0600); e != nil {
		t.Fatal(e)
	}
	var v model.VM
	if e := Read(p, &v); e != nil {
		t.Fatal(e)
	}
	if v.SchemaVersion != model.SchemaVersion || v.GuestOS() != model.FreeBSD || v.Hypervisor() != "bhyve" || v.Provisioning() != model.ProvisionMount {
		t.Fatalf("%+v", v)
	}
	if e := Write(p, v); e != nil {
		t.Fatal("upgraded record not writable:", e)
	}
}
func TestFailedWriteLeavesDestination(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "record")
	if e := os.Mkdir(p, 0700); e != nil {
		t.Fatal(e)
	}
	if e := Write(p, model.NewRecord()); e == nil {
		t.Fatal("replaced directory")
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 1 {
		t.Fatalf("temporary file leaked: %v %v", entries, e)
	}
}
