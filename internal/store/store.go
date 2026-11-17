// Package store implements atomic, version-checked durable JSON storage.
package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"vmlab/internal/model"
)

// Write atomically replaces a file and synchronizes the containing directory.
func Write(path string, value any) error {
	b, e := json.MarshalIndent(value, "", "  ")
	if e != nil {
		return e
	}
	var version model.Record
	if e = json.Unmarshal(b, &version); e != nil {
		return e
	}
	if version.SchemaVersion != model.SchemaVersion {
		return fmt.Errorf("refusing unversioned state")
	}
	dir := filepath.Dir(path)
	if e = os.MkdirAll(dir, 0750); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".state-*.tmp")
	if e != nil {
		return e
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if e = f.Chmod(0640); e != nil {
		return e
	}
	if _, e = f.Write(append(b, '\n')); e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
func Read(path string, value any) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	var v model.Record
	if e = json.Unmarshal(b, &v); e != nil {
		return e
	}
	if v.SchemaVersion < model.MinSchemaVersion || v.SchemaVersion > model.SchemaVersion {
		return fmt.Errorf("unsupported schema version %d at %s", v.SchemaVersion, path)
	}
	if e = json.Unmarshal(b, value); e != nil {
		return e
	}
	// Older records are read through field defaults and rewritten as current.
	if u, ok := value.(interface{ UpgradeRecord() }); ok && v.SchemaVersion != model.SchemaVersion {
		u.UpgradeRecord()
	}
	return nil
}
func List[T any](dir string) ([]T, error) {
	out := []T{}
	entries, e := os.ReadDir(dir)
	if e != nil {
		return nil, e
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var v T
		if e = Read(filepath.Join(dir, entry.Name()), &v); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, nil
}
