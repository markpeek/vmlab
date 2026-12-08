// Package peer identifies the local user on the other end of a control
// connection.
package peer

import (
	"context"
	"fmt"
	"net"
)

// Identity is the user and groups of the process that connected. The kernel
// takes them when the client connects, so the client can't change them
// later.
type Identity struct {
	UID uint32
	// GIDs are the process's groups, the effective group first.
	GIDs []uint32
	// Partial is set when the platform may have left groups out: FreeBSD
	// reports at most 16, and Linux before 4.13 reports only the primary
	// group. Allow then adds the user's groups from the group database.
	Partial bool
}

type contextKey struct{}

// NewContext returns ctx carrying id.
func NewContext(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, contextKey{}, id)
}

// FromContext returns the identity NewContext stored, if any.
func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(contextKey{}).(Identity)
	return id, ok
}

// FromConn reads the credentials of the process that connected to conn.
func FromConn(conn *net.UnixConn) (Identity, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	var inner error
	if err = raw.Control(func(fd uintptr) { id, inner = credentials(int(fd)) }); err != nil {
		return Identity{}, err
	}
	if inner != nil {
		return Identity{}, fmt.Errorf("read peer credentials: %w", inner)
	}
	return id, nil
}
