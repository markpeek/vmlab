package client

import (
	"errors"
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
	e := socketPermissionError("/run/control.sock", cause, fakeGroups{gid: 1005, process: []int{1001}, list: []int{1001, 1005}})
	if !errors.Is(e, syscall.EACCES) || !strings.Contains(e.Error(), "newgrp vmlab") {
		t.Fatal(e)
	}
	e = socketPermissionError("/run/control.sock", cause, fakeGroups{gid: 1005, process: []int{1001}, list: []int{1001}})
	if !strings.Contains(e.Error(), "ask an administrator") || strings.Contains(e.Error(), "newgrp") {
		t.Fatal(e)
	}
	// Already in the group: the refusal has another cause, so say nothing more.
	if e = socketPermissionError("/run/control.sock", cause, fakeGroups{gid: 1005, process: []int{1005}}); e != cause {
		t.Fatal(e)
	}
}
