package peer

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// credentials uses SO_PEERCRED, which reports the client's credentials at
// connect(2), and SO_PEERGROUPS (Linux 4.13 and later) for its
// supplementary groups.
func credentials(fd int) (Identity, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return Identity{}, err
	}
	id := Identity{UID: cred.Uid, GIDs: []uint32{cred.Gid}}
	groups, err := peerGroups(fd)
	switch {
	case errors.Is(err, unix.ENOPROTOOPT):
		id.Partial = true
	case err != nil:
		return Identity{}, err
	default:
		for _, g := range groups {
			if g != cred.Gid {
				id.GIDs = append(id.GIDs, g)
			}
		}
	}
	return id, nil
}

// peerGroups reads SO_PEERGROUPS, growing the buffer when the kernel
// reports ERANGE with the size it needs.
func peerGroups(fd int) ([]uint32, error) {
	buf := make([]uint32, 64)
	for range 3 {
		size := uint32(len(buf) * 4)
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.SOL_SOCKET, unix.SO_PEERGROUPS,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0)
		switch {
		case errno == unix.ERANGE && int(size/4) > len(buf):
			buf = make([]uint32, size/4)
		case errno != 0:
			return nil, errno
		default:
			return buf[:size/4], nil
		}
	}
	return nil, unix.ERANGE
}
