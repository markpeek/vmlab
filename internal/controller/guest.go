package controller

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/model"
	"bhyve-automation-go/internal/store"
)

func (c *Controller) prepareGuest(v model.VM) error {
	if c.Config.DryRun {
		return nil
	}
	if v.StorageBackend == "file" {
		return c.withImage(v.Disk, filepath.Join(c.runtime(v.Name), "mount"), func(device string) error {
			v.Disk = device
			return c.prepareGuestDevice(v)
		})
	}
	return c.prepareGuestDevice(v)
}

func (c *Controller) prepareGuestDevice(v model.VM) error {
	var symbols model.SymbolSet
	if e := store.Read(c.path("symbols", v.Symbols), &symbols); e != nil {
		return e
	}
	partitions, e := c.run("/sbin/gpart", "show", "-p", v.Disk)
	if e != nil {
		return e
	}
	provider, ok := strings.CutPrefix(v.Disk, "/dev/")
	if !ok {
		return fmt.Errorf("unsafe guest disk")
	}
	partition := guestPartition(partitions, provider)
	if partition == "" {
		return fmt.Errorf("guest disk has no GPT freebsd-ufs partition")
	}
	mountpoint := filepath.Join(c.runtime(v.Name), "mount")
	if e = os.MkdirAll(mountpoint, 0700); e != nil {
		return e
	}
	// MkdirAll accepts a symlink to a directory; mount would follow it.
	if info, e := os.Lstat(mountpoint); e != nil || !info.IsDir() {
		return fmt.Errorf("guest mount point %s is not a directory", mountpoint)
	}
	if _, e = c.run("/sbin/mount", "-t", "ufs", "/dev/"+partition, mountpoint); e != nil {
		return e
	}
	configErr := c.configureGuest(v, symbols, mountpoint)
	_, unmountErr := c.run("/sbin/umount", mountpoint)
	return errors.Join(configErr, unmountErr)
}

// Use os.Root to prevent symlinks in an untrusted image escaping its mount.
func (c *Controller) configureGuest(v model.VM, symbols model.SymbolSet, path string) error {
	root, e := os.OpenRoot(path)
	if e != nil {
		return e
	}
	defer func() { _ = root.Close() }()
	for _, p := range []string{"etc", "boot"} {
		i, e := root.Stat(p)
		if e != nil || !i.IsDir() {
			return fmt.Errorf("mounted partition is not a FreeBSD root filesystem")
		}
	}
	readOptional := func(p string) (string, error) {
		b, e := root.ReadFile(p)
		if os.IsNotExist(e) {
			return "", nil
		}
		return string(b), e
	}
	_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
	existing, e := readOptional("etc/rc.conf")
	if e != nil {
		return e
	}
	body := fmt.Sprintf("hostname=\"%s\"\nifconfig_vtnet0=\"inet %s/%s\"\nsshd_enable=\"YES\"\ndumpdev=\"/dev/vtbd1\"", v.Name, v.Address, prefix)
	if e = root.WriteFile("etc/rc.conf", []byte(managedBlock(existing, body, false)), 0644); e != nil {
		return e
	}
	if e = root.MkdirAll("boot/kernel", 0755); e != nil {
		return e
	}
	if e = config.Name(symbols.Name); e != nil {
		return e
	}
	if symbols.StoredAt != filepath.Join(c.Config.StateRoot, "symbol-files", symbols.Name) {
		return fmt.Errorf("invalid symbol storage")
	}
	for _, file := range symbols.Files {
		if !filepath.IsLocal(file.Path) {
			return fmt.Errorf("unsafe symbol path")
		}
		source := filepath.Join(symbols.StoredAt, file.Path)
		hash, e := hashFile(source)
		if e != nil {
			return e
		}
		if hash != file.SHA256 {
			return fmt.Errorf("symbol checksum mismatch: %s", source)
		}
		b, e := os.ReadFile(source)
		if e != nil {
			return e
		}
		if e = root.WriteFile("boot/kernel/"+filepath.Base(file.Path), b, 0644); e != nil {
			return e
		}
	}
	if c.Config.SSHAuthorizedKey != "" {
		b, e := os.ReadFile(c.Config.SSHAuthorizedKey)
		if e != nil {
			return e
		}
		key := strings.TrimSpace(string(b))
		if key == "" || strings.ContainsAny(key, "\x00\r\n") || strings.Contains(string(b), "PRIVATE KEY") {
			return fmt.Errorf("ssh_authorized_key must contain exactly one public key")
		}
		if e = root.MkdirAll("root/.ssh", 0700); e != nil {
			return e
		}
		if e = root.Chmod("root/.ssh", 0700); e != nil {
			return e
		}
		if e = root.WriteFile("root/.ssh/authorized_keys", []byte(key+"\n"), 0600); e != nil {
			return e
		}
		if e = root.Chmod("root/.ssh/authorized_keys", 0600); e != nil {
			return e
		}
		b, e = root.ReadFile("etc/ssh/sshd_config")
		if e != nil {
			return e
		}
		if e = root.WriteFile("etc/ssh/sshd_config", []byte(managedBlock(string(b), "PermitRootLogin prohibit-password\nPubkeyAuthentication yes", true)), fs.FileMode(0644)); e != nil {
			return e
		}
	}
	return nil
}
