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
func (c *Controller) freebsdRCConf(vm model.VM) string {
	_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
	block := fmt.Sprintf("hostname=\"%s\"\nifconfig_vtnet0=\"inet %s/%s\"\nsshd_enable=\"YES\"\ndumpdev=\"/dev/vtbd1\"", vm.Name, vm.Address, prefix)
	if vm.Network == model.NetworkOutbound {
		// The outbound NIC's DHCP brings the default route and resolver.
		block += "\nifconfig_vtnet1=\"SYNCDHCP\""
	}
	return block
}

// hostKeys reads the administrator's ssh_authorized_keys file, if one is
// configured.
func (c *Controller) hostKeys() ([]sshkey.Key, error) {
	if c.Config.SSHAuthorizedKeys == "" {
		return nil, nil
	}
	b, err := os.ReadFile(c.Config.SSHAuthorizedKeys)
	if err != nil {
		return nil, err
	}
	keys, err := sshkey.ParseFile(b)
	if err != nil {
		return nil, fmt.Errorf("ssh_authorized_keys %s: %w", c.Config.SSHAuthorizedKeys, err)
	}
	return keys, nil
}

// authorizedKeys are the guest's authorized_keys lines: the host's keys, then
// the key of the user who created the VM. The host file is read each time,
// so a changed file reaches guests at their next start.
func (c *Controller) authorizedKeys(vm model.VM) ([]string, error) {
	keys, err := c.hostKeys()
	if err != nil {
		return nil, err
	}
	user := []sshkey.Key{}
	if vm.PublicKey != "" {
		k, err := sshkey.Parse(vm.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("VM %s public key: %w", vm.Name, err)
		}
		user = append(user, k)
	}
	return sshkey.Merge(keys, user), nil
}

// managesKeys reports whether vmlab writes the guest's authorized_keys: always,
// even with no keys, which revokes the ones it wrote before, unless the VM
// was created with --no-ssh-key and no key reaches it.
func managesKeys(vm model.VM, keys []string) bool {
	return len(keys) > 0 || !vm.NoSSHKey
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

func (c *Controller) guestSettings(r protocol.Request, tmpl model.Template, kern model.Kernel) (guest, error) {
	settings := guest{
		os:           tmpl.GuestOS(),
		arch:         tmpl.Arch(),
		provisioning: defaultProvisioning(c.platform.name(), tmpl.GuestOS()),
	}
	var err error
	if settings.hypervisor, settings.emulated, err = c.selectEngine(settings.arch, r.Hypervisor); err != nil {
		return settings, err
	}
	if settings.os != model.FreeBSD && settings.arch != model.AMD64 {
		return settings, fmt.Errorf("%s guests must be FreeBSD", settings.arch)
	}
	methods := dumpMethods(settings.hypervisor, settings.os)
	settings.dumpMethod = methods[0]
	if r.DumpMethod != "" {
		if !slices.Contains(methods, r.DumpMethod) {
			return settings, fmt.Errorf("dump method %s is not available for %s guests on %s; use one of %s", r.DumpMethod, settings.os, settings.hypervisor, strings.Join(methods, ", "))
		}
		settings.dumpMethod = r.DumpMethod
	}
	if r.KernelArgs != "" && settings.os != model.Linux {
		return settings, fmt.Errorf("kernel arguments apply only to Linux guests")
	}
	if r.GuestDebug && settings.os != model.FreeBSD {
		return settings, fmt.Errorf("--guest-debug applies only to FreeBSD guests; a Linux guest's debug information is vmlinux, which stays on the host")
	}
	if settings.os == model.Linux && tmpl.RootDevice == "" {
		return settings, fmt.Errorf("template %s is a Linux guest without a root device; import it with --root-device", tmpl.Name)
	}
	if err = c.chooseProvisioning(&settings, r.Provisioning, tmpl, kern); err != nil {
		return settings, err
	}
	return settings, validateKernelArgs(r.KernelArgs)
}

// chooseProvisioning settles how a FreeBSD guest is prepared. A ZFS root
// can't be mounted from the host, so its template defaults to seed and
// refuses mount; seed then needs a kernel that can mount ZFS, because the
// guest replaces /boot/kernel with it.
func (c *Controller) chooseProvisioning(settings *guest, asked string, tmpl model.Template, kern model.Kernel) error {
	if tmpl.RootFS == model.RootZFS {
		settings.provisioning = model.ProvisionSeed
	}
	switch asked {
	case "":
	case model.ProvisionMount, model.ProvisionSeed:
		switch {
		case settings.os != model.FreeBSD:
			return fmt.Errorf("--provisioning applies only to FreeBSD guests; %s guests always use seed", settings.os)
		case asked == model.ProvisionMount && c.platform.name() != model.FreeBSD:
			return fmt.Errorf("mount provisioning needs a FreeBSD host")
		case asked == model.ProvisionMount && tmpl.RootFS == model.RootZFS:
			return fmt.Errorf("template %s has a ZFS root, which the host can't mount; use seed provisioning", tmpl.Name)
		}
		settings.provisioning = asked
	default:
		return fmt.Errorf("provisioning must be %s or %s", model.ProvisionMount, model.ProvisionSeed)
	}
	if settings.os != model.FreeBSD || settings.provisioning != model.ProvisionSeed || tmpl.RootFS != model.RootZFS {
		return nil
	}
	ok, err := c.kernelHasZFS(kern)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("kernel %s has no ZFS (no zfs.ko and not built in), so it can't mount template %s's ZFS root", kern.Name, tmpl.Name)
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
func validateGuest(vm model.VM) error {
	if !slices.Contains([]string{model.FreeBSD, model.Linux}, vm.GuestOS()) {
		return fmt.Errorf("invalid guest OS %q", vm.GuestOS())
	}
	if !slices.Contains([]string{config.Bhyve, config.QEMU}, vm.Hypervisor()) {
		return fmt.Errorf("invalid hypervisor %q", vm.Hypervisor())
	}
	if !slices.Contains(dumpMethods(vm.Hypervisor(), vm.GuestOS()), vm.DumpMethodName()) {
		return fmt.Errorf("invalid dump method %q", vm.DumpMethodName())
	}
	if !slices.Contains(model.Arches, vm.Arch()) {
		return fmt.Errorf("invalid architecture %q", vm.Arch())
	}
	if vm.Emulated && vm.Hypervisor() != config.QEMU || vm.Arch() != model.AMD64 && vm.GuestOS() != model.FreeBSD || vm.Arch() == model.I386 && (vm.Hypervisor() != config.Bhyve || vm.Emulated) {
		return fmt.Errorf("invalid emulated or %s guest", vm.Arch())
	}
	switch vm.Provisioning() {
	case model.ProvisionMount:
		// The host is checked at start: emulated guests use QEMU on FreeBSD.
		if vm.GuestOS() != model.FreeBSD || vm.Hypervisor() == config.QEMU && !vm.Emulated {
			return fmt.Errorf("mount provisioning needs a FreeBSD guest on a FreeBSD host")
		}
	case model.ProvisionSeed:
	default:
		return fmt.Errorf("invalid provisioning %q", vm.Provisioning())
	}
	if vm.GuestDebug && vm.GuestOS() != model.FreeBSD {
		return fmt.Errorf("guest debug files apply only to FreeBSD guests")
	}
	if vm.MAC != "" && !macRE.MatchString(vm.MAC) {
		return fmt.Errorf("invalid MAC address")
	}
	if vm.RootDevice != "" && !rootDeviceRE.MatchString(vm.RootDevice) {
		return fmt.Errorf("invalid root device")
	}
	return validateKernelArgs(vm.KernelArgs)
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
func (c *Controller) prepareGuest(vm model.VM, repair bool) (model.VM, error) {
	if vm.Provisioning() == model.ProvisionSeed {
		kern, err := c.kernelFor(vm)
		if err != nil {
			return vm, err
		}
		files, err := c.verifiedKernel(kern)
		if err != nil {
			return vm, err
		}
		if vm, err = c.writeSeedsWith(vm, kern, files); err != nil {
			return vm, err
		}
		if err = c.save(vm); err != nil || c.Config.DryRun {
			return vm, err
		}
		return vm, c.prepareLinuxRoot(vm, kern, files, repair)
	}
	if c.Config.DryRun {
		return vm, nil
	}
	if vm.StorageBackend == config.StorageFile {
		return vm, c.withImage(vm.Disk, filepath.Join(c.runtime(vm.Name), "mount"), func(device string) error {
			prepared := vm
			prepared.Disk = device
			return c.prepareGuestDevice(prepared, repair)
		})
	}
	return vm, c.prepareGuestDevice(vm, repair)
}

// fsckLog is the output of the check of a VM's root file system at its last
// start, kept because the check changes a disk a crash left behind.
func (c *Controller) fsckLog(name string) string { return filepath.Join(c.runtime(name), "fsck.log") }

// checkGuestRoot checks vm's root file system before the host mounts it.
func (c *Controller) checkGuestRoot(vm model.VM, device string, repair bool) error {
	text, err := c.platform.checkUFS(device, repair)
	return c.recordRootCheck(vm, text, err, "mounted")
}

// recordRootCheck keeps the output of a check of vm's root for vm logs and
// turns a failed check into an error that says how to repair it.
func (c *Controller) recordRootCheck(vm model.VM, text string, err error, action string) error {
	if writeErr := os.WriteFile(c.fsckLog(vm.Name), []byte(text), 0640); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	if err == nil {
		return nil
	}
	lines, _ := tail(c.fsckLog(vm.Name), 3)
	return fmt.Errorf("the root file system of VM %s is damaged and was not %s: %s; see vm logs (fsck). To repair it, which can remove damaged files, use vm start %s --repair (%w)", vm.Name, action, strings.Join(lines, "; "), vm.Name, err)
}

// prepareLinuxRoot writes a Linux guest's modules into its root before a
// direct kernel boot; see ext4.go.
func (c *Controller) prepareLinuxRoot(vm model.VM, kern model.Kernel, files []kernelFile, repair bool) error {
	defer func() { _ = os.RemoveAll(filepath.Join(c.runtime(vm.Name), "depmod")) }()
	text, err := c.writeLinuxModules(vm, kern, files, repair)
	if text == "" && err == nil {
		return nil
	}
	if errors.Is(err, errDamaged) {
		return c.recordRootCheck(vm, text, err, "written")
	}
	return errors.Join(err, c.recordRootCheck(vm, text, nil, ""))
}

func (c *Controller) prepareGuestDevice(vm model.VM, repair bool) error {
	kern, err := c.kernelFor(vm)
	if err != nil {
		return err
	}
	partitions, err := c.run(gpart, "show", "-p", vm.Disk)
	if err != nil {
		return err
	}
	provider, ok := strings.CutPrefix(vm.Disk, "/dev/")
	if !ok {
		return fmt.Errorf("unsafe guest disk")
	}
	partition := guestPartition(partitions, provider)
	if partition == "" {
		return fmt.Errorf("guest disk has no GPT freebsd-ufs partition")
	}
	mountpoint := filepath.Join(c.runtime(vm.Name), "mount")
	if err = os.MkdirAll(mountpoint, 0700); err != nil {
		return err
	}
	// MkdirAll accepts a symlink to a directory; mount would follow it.
	if info, err := os.Lstat(mountpoint); err != nil || !info.IsDir() {
		return fmt.Errorf("guest mount point %s is not a directory", mountpoint)
	}
	if err = c.checkGuestRoot(vm, "/dev/"+partition, repair); err != nil {
		return err
	}
	if err = c.platform.mount(c.platform.fsType("ufs"), "/dev/"+partition, mountpoint, false); err != nil {
		return err
	}
	configErr := c.configureGuest(vm, kern, mountpoint)
	unmountErr := c.platform.unmount(mountpoint)
	return errors.Join(configErr, unmountErr)
}

// Use os.Root to prevent symlinks in an untrusted image escaping its mount.
func (c *Controller) configureGuest(vm model.VM, kern model.Kernel, path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, p := range []string{"etc", "boot"} {
		i, err := root.Stat(p)
		if err != nil || !i.IsDir() {
			return fmt.Errorf("mounted partition is not a FreeBSD root filesystem")
		}
	}
	readOptional := func(p string) (string, error) {
		b, err := readGuestFile(root, p, maxGuestFile)
		if os.IsNotExist(err) {
			return "", nil
		}
		return string(b), err
	}
	existing, err := readOptional("etc/rc.conf")
	if err != nil {
		return err
	}
	body := c.freebsdRCConf(vm)
	if err = writeGuestFile(root, "etc/rc.conf", []byte(managedBlock(existing, body, false)), 0644); err != nil {
		return err
	}
	if err = c.installKernel(vm, kern, root); err != nil {
		return err
	}
	if err = c.configurePkgProxy(vm, root); err != nil {
		return err
	}
	sshdConfig, err := readOptional("etc/ssh/sshd_config")
	if err != nil {
		return err
	}
	// The managed sshd block carries the proxy variables as well as the key
	// policy, so it is rewritten whenever either is configured or an earlier
	// start wrote one.
	keys, err := c.authorizedKeys(vm)
	if err != nil {
		return err
	}
	manage := managesKeys(vm, keys)
	if manage || c.Config.GuestProxy != "" || strings.Contains(sshdConfig, managedStart) {
		if _, err = root.Stat("etc/ssh/sshd_config"); err != nil {
			return fmt.Errorf("guest has no etc/ssh/sshd_config: %w", err)
		}
		if err = writeGuestFile(root, "etc/ssh/sshd_config", []byte(managedBlock(sshdConfig, c.sshdManagedSettings(vm), true)), 0644); err != nil {
			return err
		}
	}
	if manage {
		if err = root.MkdirAll("root/.ssh", 0700); err != nil {
			return err
		}
		if err = root.Chmod("root/.ssh", 0700); err != nil {
			return err
		}
		if err = writeGuestFile(root, "root/.ssh/authorized_keys", authorizedKeysFile(keys), 0600); err != nil {
			return err
		}
		if err = root.Chmod("root/.ssh/authorized_keys", 0600); err != nil {
			return err
		}
	}
	return nil
}

// configurePkgProxy writes or removes the pkg repository override that lets
// a FreeBSD guest fetch packages through guest_proxy.
func (c *Controller) configurePkgProxy(vm model.VM, root *os.Root) error {
	override := ""
	if c.packageProxy(vm) != "" {
		files := []string{}
		for _, dir := range []string{"etc/pkg", "usr/local/etc/pkg/repos"} {
			entries, err := readGuestDir(root, dir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			for _, entry := range entries {
				p := dir + "/" + entry.Name()
				if !entry.Type().IsRegular() || !strings.HasSuffix(p, ".conf") || p == pkgProxyFile {
					continue
				}
				// The entry's type is only a hint; fstat decides.
				b, err := readGuestFile(root, p, maxGuestFile)
				if errors.Is(err, errNotRegular) {
					continue
				}
				if err != nil {
					return err
				}
				files = append(files, string(b))
			}
		}
		override = pkgProxyOverrides(files)
	}
	if override == "" {
		if err := root.Remove(pkgProxyFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := root.MkdirAll(filepath.Dir(pkgProxyFile), 0755); err != nil {
		return err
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
func (c *Controller) installKernel(vm model.VM, kern model.Kernel, root *os.Root) error {
	files, err := c.verifiedKernel(kern)
	if err != nil {
		return err
	}
	for _, dir := range []string{"boot/kernel", "boot/modules"} {
		if err = root.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	installed := []string{}
	for _, file := range files {
		dir := "boot/kernel/"
		if file.role != "" {
			dir = "boot/modules/"
		}
		target := dir + path.Base(file.rel)
		if strings.HasSuffix(file.rel, ".debug") && !vm.GuestDebug {
			if err := root.Remove(target); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		b, err := os.ReadFile(file.abs)
		if err != nil {
			return err
		}
		if err = writeGuestFile(root, target, b, 0644); err != nil {
			return err
		}
		if file.role != "" {
			installed = append(installed, path.Base(file.rel))
		}
	}
	previous, err := readGuestFile(root, extrasList, maxGuestFile)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, name := range strings.Fields(string(previous)) {
		if !slices.Contains(installed, name) && path.Base(name) == name && name != "." && name != ".." {
			for _, p := range []string{name, name + ".debug"} {
				if err := root.Remove("boot/modules/" + p); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
	}
	if len(installed) == 0 {
		if err = root.Remove(extrasList); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return writeGuestFile(root, extrasList, []byte(strings.Join(installed, "\n")+"\n"), 0644)
}
