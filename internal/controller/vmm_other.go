//go:build !freebsd

package controller

// vmmMaxCPUs reports false: hw.vmm.maxcpu exists only on FreeBSD.
func vmmMaxCPUs() (uint16, bool) { return 0, false }
