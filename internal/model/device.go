package model

import "fmt"

func consoleDevice(unit uint16, end string) string { return fmt.Sprintf("/dev/nmdm%d%s", unit, end) }

// QEMU runtime layout shared by the controller and console broker. A socket
// is connectable with umask permissions from the moment it is bound, so
// QEMU's QMP and serial sockets live only in this root-only directory beside
// the group-accessible console socket.
const (
	QEMUPrivateDir = "qemu"
	SerialSocket   = "serial.sock"
)
