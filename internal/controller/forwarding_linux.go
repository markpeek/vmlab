package controller

import (
	"os"
	"strings"
)

// ipForwarding reads net.ipv4.ip_forward, which NAT for bridge-mode
// outbound guests needs.
func ipForwarding() (on, known bool) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		return false, false
	}
	return strings.TrimSpace(string(b)) != "0", true
}
