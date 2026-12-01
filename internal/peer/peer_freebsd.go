package peer

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// xucredVersion is XUCRED_VERSION from <sys/ucred.h>.
const xucredVersion = 0

// credentials uses LOCAL_PEERCRED, which reports the credentials the
// client had when it called connect(2).
func credentials(fd int) (Identity, error) {
	x, e := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if e != nil {
		return Identity{}, e
	}
	if x.Version != xucredVersion {
		return Identity{}, fmt.Errorf("unexpected xucred version %d", x.Version)
	}
	n := int(x.Ngroups)
	if n < 0 || n > len(x.Groups) {
		return Identity{}, fmt.Errorf("invalid xucred group count %d", n)
	}
	return Identity{
		UID:     x.Uid,
		GIDs:    append([]uint32{}, x.Groups[:n]...),
		Partial: n == len(x.Groups),
	}, nil
}
