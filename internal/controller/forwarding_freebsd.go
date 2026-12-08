package controller

import "golang.org/x/sys/unix"

// ipForwarding reads net.inet.ip.forwarding, which NAT for bridge-mode
// outbound guests needs.
func ipForwarding() (on, known bool) {
	n, err := unix.SysctlUint32("net.inet.ip.forwarding")
	if err != nil {
		return false, false
	}
	return n != 0, true
}
