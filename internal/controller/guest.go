package controller

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/sshkey"
)

const sshdSettings = "PermitRootLogin prohibit-password\nPubkeyAuthentication yes"

// freebsdRCConf is the managed rc.conf block for a FreeBSD guest.
func (c *Controller) freebsdRCConf(v model.VM) string {
	_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
	return fmt.Sprintf("hostname=\"%s\"\nifconfig_vtnet0=\"inet %s/%s\"\nsshd_enable=\"YES\"\ndumpdev=\"/dev/vtbd1\"", v.Name, v.Address, prefix)
}

// hostKeys reads the administrator's ssh_authorized_keys file, if one is
// configured.
func (c *Controller) hostKeys() ([]sshkey.Key, error) {
	if c.Config.SSHAuthorizedKeys == "" {
		return nil, nil
	}
	b, e := os.ReadFile(c.Config.SSHAuthorizedKeys)
	if e != nil {
		return nil, e
	}
	keys, e := sshkey.ParseFile(b)
	if e != nil {
		return nil, fmt.Errorf("ssh_authorized_keys %s: %w", c.Config.SSHAuthorizedKeys, e)
	}
	return keys, nil
}

// authorizedKeys are the guest's authorized_keys lines: the host's keys, then
// the key of the user who created the VM. The host file is read each time,
// so a changed file reaches guests at their next start.
func (c *Controller) authorizedKeys(v model.VM) ([]string, error) {
	keys, e := c.hostKeys()
	if e != nil {
		return nil, e
	}
	user := []sshkey.Key{}
	if v.PublicKey != "" {
		k, e := sshkey.Parse(v.PublicKey)
		if e != nil {
			return nil, fmt.Errorf("VM %s public key: %w", v.Name, e)
		}
		user = append(user, k)
	}
	return sshkey.Merge(keys, user), nil
}

// managesKeys reports whether vmlab writes the guest's authorized_keys: always,
// even with no keys, which revokes the ones it wrote before, unless the VM
// was created with --no-ssh-key and no key reaches it.
func managesKeys(v model.VM, keys []string) bool {
	return len(keys) > 0 || !v.NoSSHKey
}

// authorizedKeysFile is the guest's authorized_keys contents.
func authorizedKeysFile(keys []string) []byte {
	if len(keys) == 0 {
		return []byte{}
	}
	return []byte(strings.Join(keys, "\n") + "\n")
}

// guest holds the guest decisions made when a VM is created.
type guest struct {
	os, arch, hypervisor, provisioning, dumpMethod string
	emulated                                       bool
}

var kernelArgsRE = regexp.MustCompile(`^[A-Za-z0-9_.,:=/+@-]+( [A-Za-z0-9_.,:=/+@-]+)*$`)

func (c *Controller) guestSettings(r protocol.Request, t model.Template, s model.Kernel) (guest, error) {
	g := guest{
		os:           t.GuestOS(),
		arch:         t.Arch(),
		provisioning: defaultProvisioning(c.platform.name(), t.GuestOS()),
	}
	var e error
	if g.hypervisor, g.emulated, e = c.selectEngine(g.arch); e != nil {
		return g, e
	}
	if g.os != model.FreeBSD && g.arch != model.AMD64 {
		return g, fmt.Errorf("%s guests must be FreeBSD", g.arch)
	}
	methods := dumpMethods(g.hypervisor, g.os)
	g.dumpMethod = methods[0]
	if r.DumpMethod != "" {
		if !slices.Contains(methods, r.DumpMethod) {
			return g, fmt.Errorf("dump method %s is not available for %s guests on %s; use one of %s", r.DumpMethod, g.os, g.hypervisor, strings.Join(methods, ", "))
		}
		g.dumpMethod = r.DumpMethod
	}
	if r.KernelArgs != "" && g.os != model.Linux {
		return g, fmt.Errorf("kernel arguments apply only to Linux guests")
	}
	if r.GuestDebug && g.os != model.FreeBSD {
		return g, fmt.Errorf("--guest-debug applies only to FreeBSD guests; a Linux guest's debug information is vmlinux, which stays on the host")
	}
	if g.os == model.Linux && t.RootDevice == "" {
		return g, fmt.Errorf("template %s is a Linux guest without a root device; import it with --root-device", t.Name)
	}
	if e = c.chooseProvisioning(&g, r.Provisioning, t, s); e != nil {
		return g, e
	}
	return g, validateKernelArgs(r.KernelArgs)
}

// chooseProvisioning settles how a FreeBSD guest is prepared. A ZFS root
// can't be mounted from the host, so its template defaults to seed and
// refuses mount; seed then needs a kernel that can mount ZFS, because the
// guest replaces /boot/kernel with it.
func (c *Controller) chooseProvisioning(g *guest, asked string, t model.Template, k model.Kernel) error {
	if t.RootFS == model.RootZFS {
		g.provisioning = model.ProvisionSeed
	}
	switch asked {
	case "":
	case model.ProvisionMount, model.ProvisionSeed:
		switch {
		case g.os != model.FreeBSD:
			return fmt.Errorf("--provisioning applies only to FreeBSD guests; %s guests always use seed", g.os)
		case asked == model.ProvisionMount && c.platform.name() != model.FreeBSD:
			return fmt.Errorf("mount provisioning needs a FreeBSD host")
		case asked == model.ProvisionMount && t.RootFS == model.RootZFS:
			return fmt.Errorf("template %s has a ZFS root, which the host can't mount; use seed provisioning", t.Name)
		}
		g.provisioning = asked
	default:
		return fmt.Errorf("provisioning must be %s or %s", model.ProvisionMount, model.ProvisionSeed)
	}
	if g.os != model.FreeBSD || g.provisioning != model.ProvisionSeed || t.RootFS != model.RootZFS {
		return nil
	}
	ok, e := c.kernelHasZFS(k)
	if e != nil {
		return e
	}
	if !ok {
		return fmt.Errorf("kernel %s has no ZFS (no zfs.ko and not built in), so it can't mount template %s's ZFS root", k.Name, t.Name)
	}
	return nil
}

func validateKernelArgs(s string) error {
	if s != "" && (len(s) > 512 || !kernelArgsRE.MatchString(s)) {
		return fmt.Errorf("kernel arguments must be space-separated words of letters, digits and _.,:=/+@-")
	}
	return nil
}

// validateGuest re-checks guest decisions read from VM state.
func validateGuest(v model.VM) error {
	if !slices.Contains([]string{model.FreeBSD, model.Linux}, v.GuestOS()) {
		return fmt.Errorf("invalid guest OS %q", v.GuestOS())
	}
	if !slices.Contains([]string{config.Bhyve, config.QEMU}, v.Hypervisor()) {
		return fmt.Errorf("invalid hypervisor %q", v.Hypervisor())
	}
	if !slices.Contains(dumpMethods(v.Hypervisor(), v.GuestOS()), v.DumpMethodName()) {
		return fmt.Errorf("invalid dump method %q", v.DumpMethodName())
	}
	if !slices.Contains(model.Arches, v.Arch()) {
		return fmt.Errorf("invalid architecture %q", v.Arch())
	}
	if v.Emulated && v.Hypervisor() != config.QEMU || v.Arch() != model.AMD64 && v.GuestOS() != model.FreeBSD || v.Arch() == model.I386 && (v.Hypervisor() != config.Bhyve || v.Emulated) {
		return fmt.Errorf("invalid emulated or %s guest", v.Arch())
	}
	switch v.Provisioning() {
	case model.ProvisionMount:
		// The host is checked at start: emulated guests use QEMU on FreeBSD.
		if v.GuestOS() != model.FreeBSD || v.Hypervisor() == config.QEMU && !v.Emulated {
			return fmt.Errorf("mount provisioning needs a FreeBSD guest on a FreeBSD host")
		}
	case model.ProvisionSeed:
	default:
		return fmt.Errorf("invalid provisioning %q", v.Provisioning())
	}
	if v.GuestDebug && v.GuestOS() != model.FreeBSD {
		return fmt.Errorf("guest debug files apply only to FreeBSD guests")
	}
	if v.MAC != "" && !macRE.MatchString(v.MAC) {
		return fmt.Errorf("invalid MAC address")
	}
	if v.RootDevice != "" && !rootDeviceRE.MatchString(v.RootDevice) {
		return fmt.Errorf("invalid root device")
	}
	return validateKernelArgs(v.KernelArgs)
}

var macRE = regexp.MustCompile(`^02:76:6d:00:[0-9a-f]{2}:[0-9a-f]{2}$`)
var rootDeviceRE = regexp.MustCompile(`^[A-Za-z0-9_./:=-]{1,128}$`)

// macFor derives a stable, locally administered MAC address from the tap
// unit, which is unique among lab VMs. The guest's network configuration
// matches it, so interface names do not matter.
func macFor(tap uint16) string {
	return fmt.Sprintf("02:76:6d:00:%02x:%02x", tap>>8, tap&0xff)
}

// prepareGuest configures the guest before boot. Mount mode edits the
// FreeBSD root directly; seed mode regenerates the seed and payload disks.
func (c *Controller) prepareGuest(v model.VM, repair bool) (model.VM, error) {
	if v.Provisioning() == model.ProvisionSeed {
		kern, e := c.kernelFor(v)
		if e != nil {
			return v, e
		}
		files, e := c.verifiedKernel(kern)
		if e != nil {
			return v, e
		}
		if v, e = c.writeSeedsWith(v, kern, files); e != nil {
			return v, e
		}
		if e = c.save(v); e != nil || c.Config.DryRun {
			return v, e
		}
		return v, c.prepareLinuxRoot(v, kern, files, repair)
	}
	if c.Config.DryRun {
		return v, nil
	}
	if v.StorageBackend == config.StorageFile {
		return v, c.withImage(v.Disk, filepath.Join(c.runtime(v.Name), "mount"), func(device string) error {
			prepared := v
			prepared.Disk = device
			return c.prepareGuestDevice(prepared, repair)
		})
	}
	return v, c.prepareGuestDevice(v, repair)
}

// fsckLog is the output of the check of v's root file system at its last
// start, kept because the check changes a disk a crash left behind.
func (c *Controller) fsckLog(name string) string { return filepath.Join(c.runtime(name), "fsck.log") }

// checkGuestRoot checks v's root file system before the host mounts it.
func (c *Controller) checkGuestRoot(v model.VM, device string, repair bool) error {
	text, e := c.platform.checkUFS(device, repair)
	return c.recordRootCheck(v, text, e, "mounted")
}

// recordRootCheck keeps the output of a check of v's root for vm logs and
// turns a failed check into an error that says how to repair it.
func (c *Controller) recordRootCheck(v model.VM, text string, e error, action string) error {
	if writeErr := os.WriteFile(c.fsckLog(v.Name), []byte(text), 0640); writeErr != nil {
		return errors.Join(e, writeErr)
	}
	if e == nil {
		return nil
	}
	lines, _ := tail(c.fsckLog(v.Name), 3)
	return fmt.Errorf("the root file system of VM %s is damaged and was not %s: %s; see vm logs (fsck). To repair it, which can remove damaged files, use vm start %s --repair (%w)", v.Name, action, strings.Join(lines, "; "), v.Name, e)
}

// prepareLinuxRoot writes a Linux guest's modules into its root before a
// direct kernel boot; see ext4.go.
func (c *Controller) prepareLinuxRoot(v model.VM, kern model.Kernel, files []kernelFile, repair bool) error {
	defer func() { _ = os.RemoveAll(filepath.Join(c.runtime(v.Name), "depmod")) }()
	text, e := c.writeLinuxModules(v, kern, files, repair)
	if text == "" && e == nil {
		return nil
	}
	if errors.Is(e, errDamaged) {
		return c.recordRootCheck(v, text, e, "written")
	}
	return errors.Join(e, c.recordRootCheck(v, text, nil, ""))
}

func (c *Controller) prepareGuestDevice(v model.VM, repair bool) error {
	kern, e := c.kernelFor(v)
	if e != nil {
		return e
	}
	partitions, e := c.run(gpart, "show", "-p", v.Disk)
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
	if e = c.checkGuestRoot(v, "/dev/"+partition, repair); e != nil {
		return e
	}
	if e = c.platform.mount(c.platform.fsType("ufs"), "/dev/"+partition, mountpoint, false); e != nil {
		return e
	}
	configErr := c.configureGuest(v, kern, mountpoint)
	unmountErr := c.platform.unmount(mountpoint)
	return errors.Join(configErr, unmountErr)
}

// Use os.Root to prevent symlinks in an untrusted image escaping its mount.
func (c *Controller) configureGuest(v model.VM, kern model.Kernel, path string) error {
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
		b, e := readGuestFile(root, p, maxGuestFile)
		if os.IsNotExist(e) {
			return "", nil
		}
		return string(b), e
	}
	existing, e := readOptional("etc/rc.conf")
	if e != nil {
		return e
	}
	body := c.freebsdRCConf(v)
	if e = writeGuestFile(root, "etc/rc.conf", []byte(managedBlock(existing, body, false)), 0644); e != nil {
		return e
	}
	if e = c.installKernel(v, kern, root); e != nil {
		return e
	}
	if e = c.configurePkgProxy(root); e != nil {
		return e
	}
	sshdConfig, e := readOptional("etc/ssh/sshd_config")
	if e != nil {
		return e
	}
	// The managed sshd block carries the proxy variables as well as the key
	// policy, so it is rewritten whenever either is configured or an earlier
	// start wrote one.
	keys, e := c.authorizedKeys(v)
	if e != nil {
		return e
	}
	manage := managesKeys(v, keys)
	if manage || c.Config.GuestProxy != "" || strings.Contains(sshdConfig, managedStart) {
		if _, e = root.Stat("etc/ssh/sshd_config"); e != nil {
			return fmt.Errorf("guest has no etc/ssh/sshd_config: %w", e)
		}
		if e = writeGuestFile(root, "etc/ssh/sshd_config", []byte(managedBlock(sshdConfig, c.sshdManagedSettings(), true)), 0644); e != nil {
			return e
		}
	}
	if manage {
		if e = root.MkdirAll("root/.ssh", 0700); e != nil {
			return e
		}
		if e = root.Chmod("root/.ssh", 0700); e != nil {
			return e
		}
		if e = writeGuestFile(root, "root/.ssh/authorized_keys", authorizedKeysFile(keys), 0600); e != nil {
			return e
		}
		if e = root.Chmod("root/.ssh/authorized_keys", 0600); e != nil {
			return e
		}
	}
	return nil
}

// configurePkgProxy writes or removes the pkg repository override that lets
// a FreeBSD guest fetch packages through guest_proxy.
func (c *Controller) configurePkgProxy(root *os.Root) error {
	override := ""
	if c.Config.GuestProxy != "" {
		files := []string{}
		for _, dir := range []string{"etc/pkg", "usr/local/etc/pkg/repos"} {
			entries, e := readGuestDir(root, dir)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return e
			}
			for _, entry := range entries {
				p := dir + "/" + entry.Name()
				if !entry.Type().IsRegular() || !strings.HasSuffix(p, ".conf") || p == pkgProxyFile {
					continue
				}
				// The entry's type is only a hint; fstat decides.
				b, e := readGuestFile(root, p, maxGuestFile)
				if errors.Is(e, errNotRegular) {
					continue
				}
				if e != nil {
					return e
				}
				files = append(files, string(b))
			}
		}
		override = pkgProxyOverrides(files)
	}
	if override == "" {
		if e := root.Remove(pkgProxyFile); e != nil && !os.IsNotExist(e) {
			return e
		}
		return nil
	}
	if e := root.MkdirAll(filepath.Dir(pkgProxyFile), 0755); e != nil {
		return e
	}
	return writeGuestFile(root, pkgProxyFile, []byte(override), 0644)
}

// extrasList names the out-of-tree modules vmlab installed in /boot/modules,
// so a later start removes those its kernel no longer has.
const extrasList = "boot/modules/.vmlab-modules"

// installKernel writes the kernel and its modules into a mounted FreeBSD
// guest: the kernel's own in /boot/kernel, out-of-tree ones in /boot/modules.
// Debug files stay on the host, where kgdb reads them, unless the VM asked
// for them; copies from earlier starts are removed.
func (c *Controller) installKernel(v model.VM, k model.Kernel, root *os.Root) error {
	files, e := c.verifiedKernel(k)
	if e != nil {
		return e
	}
	for _, dir := range []string{"boot/kernel", "boot/modules"} {
		if e = root.MkdirAll(dir, 0755); e != nil {
			return e
		}
	}
	installed := []string{}
	for _, f := range files {
		dir := "boot/kernel/"
		if f.role != "" {
			dir = "boot/modules/"
		}
		target := dir + path.Base(f.rel)
		if strings.HasSuffix(f.rel, ".debug") && !v.GuestDebug {
			if e := root.Remove(target); e != nil && !os.IsNotExist(e) {
				return e
			}
			continue
		}
		b, e := os.ReadFile(f.abs)
		if e != nil {
			return e
		}
		if e = writeGuestFile(root, target, b, 0644); e != nil {
			return e
		}
		if f.role != "" {
			installed = append(installed, path.Base(f.rel))
		}
	}
	previous, e := readGuestFile(root, extrasList, maxGuestFile)
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	for _, name := range strings.Fields(string(previous)) {
		if !slices.Contains(installed, name) && path.Base(name) == name && name != "." && name != ".." {
			for _, p := range []string{name, name + ".debug"} {
				if e := root.Remove("boot/modules/" + p); e != nil && !os.IsNotExist(e) {
					return e
				}
			}
		}
	}
	if len(installed) == 0 {
		if e = root.Remove(extrasList); e != nil && !os.IsNotExist(e) {
			return e
		}
		return nil
	}
	return writeGuestFile(root, extrasList, []byte(strings.Join(installed, "\n")+"\n"), 0644)
}
