package controller

import (
	"path/filepath"
	"time"

	"vmlab/internal/runner"
)

// Host commands are bounded by these limits, chosen per program. The tools
// that parse guest-controlled data (savecore, fsck_ffs, e2fsprogs, kgdb and
// crash) get the longest, since a large dump or disk legitimately takes
// minutes; the timeout is there so a crafted one can't hold the controller,
// and with it every lab user's requests, for good. A killed command fails
// its step: a dump that wasn't collected stays on its device to collect
// again, and a root that wasn't checked isn't booted.
const (
	// maxCommandOutput bounds a command's stdout and its stderr.
	maxCommandOutput = 64 << 20
	// parseTimeout covers checking a guest disk or extracting its dump.
	parseTimeout = 30 * time.Minute
	// analyzeTimeout covers one kgdb or crash run over a vmcore.
	analyzeTimeout = 15 * time.Minute
	// storageTimeout covers zfs, debugfs and depmod.
	storageTimeout = 10 * time.Minute
	// attachTimeout covers mounting, unmounting and attaching images.
	attachTimeout = 5 * time.Minute
	// defaultTimeout covers everything else: network, process and
	// hypervisor queries that return at once.
	defaultTimeout = 2 * time.Minute
)

var programTimeouts = map[string]time.Duration{
	"savecore": parseTimeout, "fsck_ffs": parseTimeout, "e2fsck": parseTimeout,
	"fsck": parseTimeout, "fsck.ext2": parseTimeout, "fsck.ext3": parseTimeout, "fsck.ext4": parseTimeout,
	"zfs": storageTimeout, "debugfs": storageTimeout, "depmod": storageTimeout,
	"mount": attachTimeout, "umount": attachTimeout, "mdconfig": attachTimeout, "losetup": attachTimeout,
}

func (c *Controller) commandLimits(program string) runner.Limits {
	timeout, ok := programTimeouts[filepath.Base(program)]
	switch {
	case program == c.Config.KGDB || program == c.Config.Crash:
		timeout = analyzeTimeout
	case !ok:
		timeout = defaultTimeout
	}
	return runner.Limits{Timeout: timeout, MaxOutput: maxCommandOutput}
}
