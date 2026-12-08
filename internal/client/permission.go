package client

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
)

// groupLookup reports group facts for socketPermissionError; tests replace it.
type groupLookup interface {
	// socketGroup returns the group ID and name owning path.
	socketGroup(path string) (gid int, name string, err error)
	// processGroups returns the group IDs this process runs with.
	processGroups() ([]int, error)
	// memberGroups returns the group IDs the user database lists for the
	// current user, which include groups added after this session began.
	memberGroups() ([]int, error)
}

// socketPermissionError explains a refused control socket. The usual cause
// is a session started before the user joined the socket group: the group
// database lists the membership, but this process does not have it.
func socketPermissionError(socket string, cause error, g groupLookup) error {
	gid, name, err := g.socketGroup(socket)
	if err != nil {
		return cause
	}
	have, err := g.processGroups()
	if err != nil || slices.Contains(have, gid) {
		return cause
	}
	listed, err := g.memberGroups()
	if err == nil && slices.Contains(listed, gid) {
		return fmt.Errorf("%w: you are in group %s, but this session started before you were added; log in again or run 'newgrp %s'", cause, name, name)
	}
	return fmt.Errorf("%w: the control socket needs group %s; ask an administrator to add you, then log in again", cause, name)
}

type systemGroups struct{}

func (systemGroups) socketGroup(path string) (int, string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrPermission) {
		// The runtime directory is closed to others and has the same group.
		info, err = os.Stat(filepath.Dir(path))
	}
	if err != nil {
		return 0, "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, "", fmt.Errorf("no ownership for %s", path)
	}
	gid := int(st.Gid)
	name := strconv.Itoa(gid)
	if g, err := user.LookupGroupId(name); err == nil {
		name = g.Name
	}
	return gid, name, nil
}

func (systemGroups) processGroups() ([]int, error) {
	groups, err := os.Getgroups()
	if err != nil {
		return nil, err
	}
	return append(groups, os.Getegid()), nil
}

func (systemGroups) memberGroups() ([]int, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if n, err := strconv.Atoi(id); err == nil {
			out = append(out, n)
		}
	}
	return out, nil
}
