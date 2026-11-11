//go:build !freebsd || !amd64 || !cgo

package stats

import "fmt"

func Read(name string, _ uint16) (VMStats, error) {
	return VMStats{Name: name}, fmt.Errorf("VM statistics require FreeBSD/amd64 with cgo and libvmmapi")
}
