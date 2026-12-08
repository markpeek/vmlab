package controller

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// platform is the host operating system: its networking, storage attachment
// and process tools. It knows nothing of the hypervisor.
type platform interface {
	// name is the operating system, model.FreeBSD or model.Linux.
	name() string
	doctor() []protocol.DoctorCheck
	// processes verifies the identity of helper processes.
	processes(r runner.Runner) Processes
	// hasSavecore reports whether FreeBSD's savecore(8) collects and clears
	// FreeBSD dumps; other hosts use the built-in reader.
	hasSavecore() bool
	// seccomp reports whether QEMU's -sandbox works here.
	seccomp() bool

	// hostTaps reports tap units that exist on the host.
	hostTaps() (map[uint16]bool, error)
	// network ensures vm's tap on bridge and reports whether it created the
	// tap. With lab it also creates the lab bridge when missing; any other
	// bridge is the administrator's and must exist.
	network(vm model.VM, tap, bridge string, lab bool) (createdTap bool, err error)
	destroyTap(tap string) error
	// releaseTap destroys tap, one of vm's, if vm owns it; bridge is the
	// bridge it would be a member of.
	releaseTap(vm model.VM, tap, bridge string) error

	// Raw image attachment for file storage.
	attachedImages(path string) ([]string, error)
	mounts() ([]mountEntry, error)
	attachImage(path string, readOnly bool) (string, error)
	detachImage(device string) error
	mount(fstype, device, mountpoint string, readOnly bool) error
	unmount(mountpoint string) error
	// checkUFS checks an unmounted UFS file system before it is mounted,
	// fixing what is safe to fix; with repair it fixes everything. It
	// returns the checker's output.
	checkUFS(device string, repair bool) (string, error)
	// ext4Tools are the host's e2fsprogs and depmod, for Linux guest roots.
	ext4Tools() ext4Tools
	// partitionDevice names partition n (0: the whole disk) of an attached
	// image or volume.
	partitionDevice(disk string, n int) string
	// fsType maps a portable file system name ("ufs", "ext4", "msdos") to
	// this host's mount type.
	fsType(name string) string
}

// mountEntry is a mounted device (without /dev/) and its mount point.
type mountEntry struct{ device, mountpoint string }

// hostSystem is the operating system and architecture of this host. A dry run
// models the amd64 host its hypervisor is native to, so either can be tried
// anywhere.
func hostSystem(cfg config.Config) (hostOS, arch string) {
	if !cfg.DryRun {
		return runtime.GOOS, runtime.GOARCH
	}
	if cfg.Hypervisor == config.QEMU {
		return model.Linux, model.AMD64
	}
	return model.FreeBSD, model.AMD64
}

func newPlatform(c *Controller, hostOS string) platform {
	if hostOS == model.Linux {
		return &linuxPlatform{c: c}
	}
	return &freebsdPlatform{c: c}
}

// defaultProvisioning prepares a FreeBSD guest on a FreeBSD host by mounting
// its root; every other pairing uses a seed disk.
func defaultProvisioning(hostOS, guestOS string) string {
	if hostOS == model.FreeBSD && guestOS == model.FreeBSD {
		return model.ProvisionMount
	}
	return model.ProvisionSeed
}

func processLive(pid uint32) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(int(pid), 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
func signalProcess(pid uint32) error {
	if pid <= 1 {
		return fmt.Errorf("unsafe PID")
	}
	return syscall.Kill(int(pid), syscall.SIGTERM)
}

func regularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}
func binaryChecks(paths ...string) []protocol.DoctorCheck {
	checks := []protocol.DoctorCheck{}
	for _, p := range paths {
		ok := regularFile(p)
		checks = append(checks, protocol.DoctorCheck{
			Name:   "binary:" + p,
			OK:     ok,
			Detail: map[bool]string{true: "present", false: "missing"}[ok],
		})
	}
	return checks
}

// optionalBinary reports a tool that only some workflows need; its absence
// is reported but does not fail the doctor.
func optionalBinary(name, p string) protocol.DoctorCheck {
	if regularFile(p) {
		return protocol.DoctorCheck{
			Name:   name,
			OK:     true,
			Detail: p,
		}
	}
	return protocol.DoctorCheck{
		Name:   name,
		OK:     true,
		Detail: p + " not installed; analysis on this host is unavailable",
	}
}

// deviceChecks reports whether character devices exist.
func deviceChecks(paths ...string) []protocol.DoctorCheck {
	checks := []protocol.DoctorCheck{}
	for _, dev := range paths {
		info, err := os.Stat(dev)
		ok := err == nil && info.Mode()&os.ModeCharDevice != 0
		checks = append(checks, protocol.DoctorCheck{
			Name:   "device:" + dev,
			OK:     ok,
			Detail: map[bool]string{true: "present", false: "missing"}[ok],
		})
	}
	return checks
}
