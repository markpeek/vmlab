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
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return Identity{}, err
	}
	if cred.Version != xucredVersion {
		return Identity{}, fmt.Errorf("unexpected xucred version %d", cred.Version)
	}
	n := int(cred.Ngroups)
	if n < 0 || n > len(cred.Groups) {
		return Identity{}, fmt.Errorf("invalid xucred group count %d", n)
	}
	return Identity{
		UID:     cred.Uid,
		GIDs:    append([]uint32{}, cred.Groups[:n]...),
		Partial: n == len(cred.Groups),
	}, nil
}
