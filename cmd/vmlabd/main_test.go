package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --merge-config writes to standard output for "-", and otherwise creates
// a file only its owner reads, refusing one that exists.
func TestMergeConfigOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vmlab.toml")
	if err := os.WriteFile(path, []byte("bridge = \"bridge7\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".example", []byte("# The lab bridge.\nbridge = \"bridge1\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	want := "# The lab bridge.\nbridge = \"bridge7\"\n"
	var stdout bytes.Buffer
	if err := mergeConfig(&stdout, path, "", "-", false); err != nil || stdout.String() != want {
		t.Fatalf("%q %v", stdout.String(), err)
	}
	output := filepath.Join(dir, "vmlab.toml.new")
	if err := mergeConfig(&stdout, path, "", output, false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(output)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	if got, readErr := os.ReadFile(output); readErr != nil || string(got) != want {
		t.Fatalf("%q %v", got, readErr)
	}
	if err = mergeConfig(&stdout, path, "", output, false); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Fatal(err)
	}
}
