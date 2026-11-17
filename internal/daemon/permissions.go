package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

// tightenTree repairs state left by releases that made directories 2770 and
// files 0660: it strips group and other write and, when running as root,
// takes ownership of entries a lab user created, since an owner can still
// modify them after write bits are removed. The walk is pre-order, so each
// directory is closed to the group before its entries are listed. It never
// follows symlinks, leaves sockets writable for clients, does not cross into
// another filesystem such as a guest mounted for preparation, and skips the
// given subtrees.
func tightenTree(top string, skip ...string) error {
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
		kind := uint32(st.Mode) & unix.S_IFMT
		mode := uint32(st.Mode) & 07777
		if kind == unix.S_IFLNK || kind == unix.S_IFSOCK || mode&0022 == 0 {
			return nil
		}
		return unix.Fchmodat(unix.AT_FDCWD, path, mode&^0022, unix.AT_SYMLINK_NOFOLLOW)
	})
}
