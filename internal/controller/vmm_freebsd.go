package controller

import (
	"math"

	"golang.org/x/sys/unix"
)

// vmmMaxCPUs reads hw.vmm.maxcpu, the most vCPUs bhyve gives one guest. It
// reports false when vmm.ko isn't loaded.
func vmmMaxCPUs() (uint16, bool) {
	n, err := unix.SysctlUint32("hw.vmm.maxcpu")
	if err != nil || n == 0 || n > math.MaxUint16 {
		return 0, false
	}
	return uint16(n), true
}
