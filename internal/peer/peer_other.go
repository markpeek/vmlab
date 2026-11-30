//go:build !freebsd && !linux

package peer

import "errors"

func credentials(int) (Identity, error) {
	return Identity{}, errors.New("peer credentials need FreeBSD or Linux")
}
