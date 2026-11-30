package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"vmlab/internal/config"

	"golang.org/x/sys/unix"
)

// tightenTree repairs state left by releases that made directories 2770 and
// files 0660: it strips group and other write and, when running as root,
// takes ownership of entries a lab user created, since an owner can still
// modify them after write bits are removed. The walk is pre-order, so each
// directory is closed to the group before its entries are listed. It never
// follows symlinks, leaves sockets writable for clients, does not cross into
// another filesystem such as a guest mounted for preparation, and skips the
// given subtrees. With a regroup rule, entries in group regroup.from are
// moved to group regroup.to.
func tightenTree(top string, regroup *groupChange, skip ...string) error {
	// Configured roots are trusted and may be symlinks, such as /var/db on
	// another volume. Walk their targets, and match skips against the same
	// resolved paths.
	top, e := filepath.EvalSymlinks(top)
	if e != nil {
		return e
	}
	resolved := []string{}
	for _, s := range skip {
		if r, e := filepath.EvalSymlinks(s); e == nil {
			resolved = append(resolved, r)
		}
	}
	skip = resolved
	var topDev uint64
	root := os.Geteuid() == 0
	return filepath.WalkDir(top, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if slices.Contains(skip, path) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		var st unix.Stat_t
		if e = unix.Lstat(path, &st); e != nil {
			return e
		}
		if path == top {
			topDev = uint64(st.Dev)
		} else if uint64(st.Dev) != topDev {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if root && st.Uid != 0 {
			if e = os.Lchown(path, 0, -1); e != nil {
				return e
			}
		}
		if regroup != nil && int(st.Gid) == regroup.from && (root || int(st.Uid) == os.Geteuid()) {
			if e = os.Lchown(path, -1, regroup.to); e != nil {
				return e
			}
		}
		kind := uint32(st.Mode) & unix.S_IFMT
		mode := uint32(st.Mode) & 07777
		if kind == unix.S_IFLNK || kind == unix.S_IFSOCK || mode&0022 == 0 {
			return nil
		}
		if kind == unix.S_IFCHR || kind == unix.S_IFBLK {
			return nil
		}
		return chmodNoFollow(path, mode&^0022)
	})
}

// groupChange moves entries from one group to another.
type groupChange struct{ from, to int }

// chmodNoFollow changes a mode without following a symlink swapped in after
// the walk examined path. Linux kernels before 6.6 reject fchmodat with
// AT_SYMLINK_NOFOLLOW, so there the entry is opened without following links
// and changed through its descriptor.
func chmodNoFollow(path string, mode uint32) error {
	e := unix.Fchmodat(unix.AT_FDCWD, path, mode, unix.AT_SYMLINK_NOFOLLOW)
	if e != unix.EOPNOTSUPP && e != unix.ENOTSUP && e != unix.ENOSYS {
		return e
	}
	fd, e := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if e != nil {
		return e
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Fchmod(fd, mode)
}

// prepareDirectories also migrates a file storage root outside state_root.
// Image directories remain private while state/log directories are readable
// by the lab group and guest-owned shares are excluded from the migration.
func prepareDirectories(cfg config.Config, gid int) error {
	roots := []struct {
		path string
		mode os.FileMode
	}{
		{cfg.StateRoot, os.ModeSetgid | 0750},
		{cfg.ArtifactRoot, os.ModeSetgid | 0750},
		{cfg.RuntimeRoot(), os.ModeSetgid | 0750},
	}
	if cfg.StorageBackend == config.StorageFile {
		roots = append(roots, struct {
			path string
			mode os.FileMode
		}{cfg.StorageRoot, 0700})
	}
	for _, root := range roots {
		if err := os.MkdirAll(root.path, root.mode.Perm()); err != nil {
			return err
		}
		if err := os.Chown(root.path, -1, gid); err != nil {
			return err
		}
		if err := os.Chmod(root.path, root.mode); err != nil {
			return err
		}
	}
	// systemd resets a unit's RuntimeDirectory to root:root, recursively, at
	// every start. Units from earlier releases declared one, which left
	// vms/NAME and console.sock out of the lab group after a restart. Entries
	// under the runtime root get the group they inherited from its set-group-ID
	// directory back; their modes already limit what the group can do.
	runtime := filepath.Clean(cfg.RuntimeRoot())
	for _, root := range roots {
		var regroup *groupChange
		if filepath.Clean(root.path) == runtime && gid != 0 {
			regroup = &groupChange{from: 0, to: gid}
		}
		if err := tightenTree(root.path, regroup, filepath.Join(cfg.StateRoot, "shares")); err != nil {
			return err
		}
	}
	return nil
}
