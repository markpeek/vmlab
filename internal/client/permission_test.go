package client

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type fakeGroups struct {
	gid           int
	process, list []int
}

func (f fakeGroups) socketGroup(string) (int, string, error) { return f.gid, "vmlab", nil }
func (f fakeGroups) processGroups() ([]int, error)           { return f.process, nil }
func (f fakeGroups) memberGroups() ([]int, error)            { return f.list, nil }

func TestSocketPermissionError(t *testing.T) {
	cause := syscall.EACCES
	err := socketPermissionError("/run/control.sock", cause, fakeGroups{
		gid:     1005,
		process: []int{1001},
		list:    []int{1001, 1005},
	})
	if !errors.Is(err, syscall.EACCES) || !strings.Contains(err.Error(), "newgrp vmlab") {
		t.Fatal(err)
	}
	err = socketPermissionError("/run/control.sock", cause, fakeGroups{
		gid:     1005,
		process: []int{1001},
		list:    []int{1001},
	})
	if !strings.Contains(err.Error(), "ask an administrator") || strings.Contains(err.Error(), "newgrp") {
		t.Fatal(err)
	}
	// Already in the group: the refusal has another cause, so say nothing more.
	if err = socketPermissionError("/run/control.sock", cause, fakeGroups{gid: 1005, process: []int{1005}}); err != cause {
		t.Fatal(err)
	}
}

// The runtime directory is closed to users outside the group, who then can't
// stat the socket either.
func TestSocketGroupBehindClosedDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can stat anything")
	}
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "control.sock")
	if err := os.WriteFile(socket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	want, _, err := systemGroups{}.socketGroup(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0700) }()
	if got, name, err := (systemGroups{}).socketGroup(socket); err != nil || got != want || name == "" {
		t.Fatal(got, name, err)
	}
}
