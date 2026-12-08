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
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	var version model.Record
	if err = json.Unmarshal(data, &version); err != nil {
		return err
	}
	if version.SchemaVersion != model.SchemaVersion {
		return fmt.Errorf("refusing unversioned state")
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if err = f.Chmod(0640); err != nil {
		return err
	}
	if _, err = f.Write(append(data, '\n')); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
func Read(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var v model.Record
	if err = json.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.SchemaVersion < model.MinSchemaVersion || v.SchemaVersion > model.SchemaVersion {
		return fmt.Errorf("unsupported schema version %d at %s", v.SchemaVersion, path)
	}
	if err = json.Unmarshal(data, value); err != nil {
		return err
	}
	// Older records are read through field defaults and rewritten as current.
	if u, ok := value.(interface{ UpgradeRecord() }); ok && v.SchemaVersion != model.SchemaVersion {
		u.UpgradeRecord()
	}
	return nil
}
func List[T any](dir string) ([]T, error) {
	out := []T{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var v T
		if err = Read(filepath.Join(dir, entry.Name()), &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
