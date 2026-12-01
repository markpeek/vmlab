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
	e := socketPermissionError("/run/control.sock", cause, fakeGroups{
		gid:     1005,
		process: []int{1001},
		list:    []int{1001, 1005},
	})
	if !errors.Is(e, syscall.EACCES) || !strings.Contains(e.Error(), "newgrp vmlab") {
		t.Fatal(e)
	}
	e = socketPermissionError("/run/control.sock", cause, fakeGroups{
		gid:     1005,
		process: []int{1001},
		list:    []int{1001},
	})
	if !strings.Contains(e.Error(), "ask an administrator") || strings.Contains(e.Error(), "newgrp") {
		t.Fatal(e)
	}
	// Already in the group: the refusal has another cause, so say nothing more.
	if e = socketPermissionError("/run/control.sock", cause, fakeGroups{gid: 1005, process: []int{1005}}); e != cause {
		t.Fatal(e)
	}
}

// The runtime directory is closed to users outside the group, who then can't
// stat the socket either.
func TestSocketGroupBehindClosedDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can stat anything")
	}
	dir := filepath.Join(t.TempDir(), "run")
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	socket := filepath.Join(dir, "control.sock")
	if e := os.WriteFile(socket, nil, 0600); e != nil {
		t.Fatal(e)
	}
	want, _, e := systemGroups{}.socketGroup(socket)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Chmod(dir, 0); e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.Chmod(dir, 0700) }()
	if got, name, e := (systemGroups{}).socketGroup(socket); e != nil || got != want || name == "" {
		t.Fatal(got, name, e)
	}
}
