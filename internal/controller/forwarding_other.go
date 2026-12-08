//go:build !freebsd && !linux

package controller

// ipForwarding reports unknown on hosts vmlab doesn't run on.
func ipForwarding() (on, known bool) { return false, false }
