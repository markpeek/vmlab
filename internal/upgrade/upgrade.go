// Package upgrade records the settings vmlabd runs with, so that a newer
// release's vmlabd --check can report, before vmlabd restarts, which
// settings an upgrade changes: a default that changed under a setting
// vmlab.toml leaves unset changes behavior with no edit to the file.
package upgrade

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/store"
)

// Generation numbers releases by the upgrade steps they need that settings
// and state can't show, such as a changed rc script. Raise it with each such
// step and add the step to the controller's upgrade notes; a snapshot's
// generation then says which steps the running vmlabd's release has had.
// Releases before snapshots existed are generation 0.
const Generation = 1

// fileName is the snapshot's name in state_root.
const fileName = "applied-config.json"

// Snapshot is what vmlabd recorded at its last start.
type Snapshot struct {
	model.Record
	// Generation is the Generation of the vmlabd that wrote it.
	Generation int `json:"generation"`
	// Settings are every setting's effective value, by its vmlab.toml name.
	Settings map[string]Setting `json:"settings"`
}

// Setting is one setting's effective value.
type Setting struct {
	Value json.RawMessage `json:"value"`
	// FromFile is set when vmlab.toml gives the value; otherwise it is the
	// default.
	FromFile bool `json:"from_file,omitempty"`
}

// Path is the snapshot's file.
func Path(cfg config.Config) string { return filepath.Join(cfg.StateRoot, fileName) }

// Capture takes cfg's effective settings, after Normalize, as vmlabd runs
// with them.
func Capture(cfg config.Config) (Snapshot, error) {
	snap := Snapshot{
		Record:     model.NewRecord(),
		Generation: Generation,
		Settings:   map[string]Setting{},
	}
	value := reflect.ValueOf(cfg)
	for i := range value.NumField() {
		field := value.Type().Field(i)
		key, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
		if key == "" || key == "-" {
			continue
		}
		setting := value.Field(i).Interface()
		// An unset list and an empty one are the same setting.
		if field.Type.Kind() == reflect.Slice && value.Field(i).IsNil() {
			setting = []string{}
		}
		// Values are shown as vmlab.toml writes them, so "&" stays "&".
		var data bytes.Buffer
		encoder := json.NewEncoder(&data)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(setting); err != nil {
			return snap, fmt.Errorf("setting %s: %w", key, err)
		}
		snap.Settings[key] = Setting{
			Value:    bytes.TrimSuffix(data.Bytes(), []byte("\n")),
			FromFile: cfg.InFile(key),
		}
	}
	return snap, nil
}

// Save records cfg as the settings vmlabd runs with.
func Save(cfg config.Config) error {
	snap, err := Capture(cfg)
	if err != nil {
		return err
	}
	return store.Write(Path(cfg), snap)
}

// Load reads the snapshot the running vmlabd saved. found is false when
// there is none, as when that vmlabd predates snapshots.
func Load(cfg config.Config) (snap Snapshot, found bool, err error) {
	err = store.Read(Path(cfg), &snap)
	if errors.Is(err, fs.ErrNotExist) {
		return snap, false, nil
	}
	return snap, err == nil, err
}

// Change is a setting whose effective value differs between two snapshots.
type Change struct {
	Key      string
	Old, New Setting
	// Added is set for a setting the earlier release didn't have; Old is
	// then empty.
	Added bool
}

// Diff lists the settings whose values differ from old to cur, sorted by
// name. Settings only old has were removed; loading vmlab.toml already
// names those that it still sets.
func Diff(old, cur Snapshot) []Change {
	changes := []Change{}
	for key, now := range cur.Settings {
		was, ok := old.Settings[key]
		if !ok {
			changes = append(changes, Change{
				Key:   key,
				New:   now,
				Added: true,
			})
			continue
		}
		if !sameJSON(was.Value, now.Value) {
			changes = append(changes, Change{
				Key: key,
				Old: was,
				New: now,
			})
		}
	}
	slices.SortFunc(changes, func(a, b Change) int { return strings.Compare(a.Key, b.Key) })
	return changes
}

// sameJSON compares two JSON values regardless of layout: the snapshot file
// is indented, so a stored list spans lines.
func sameJSON(a, b json.RawMessage) bool {
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return bytes.Equal(a, b)
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

// Show renders a setting's value as it is written in vmlab.toml.
func Show(value json.RawMessage) string {
	var compact bytes.Buffer
	if json.Compact(&compact, value) != nil {
		return string(value)
	}
	return compact.String()
}
