package controller

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/fat"
	"vmlab/internal/model"
	"vmlab/internal/supervisor"
)

// Volume labels guests look for. cloud-init's NoCloud source requires CIDATA;
// the FreeBSD vmlab rc.d hook reads the same volume.
const (
	seedLabel    = "CIDATA"
	payloadLabel = "VMLABPAYLD"
)

func (c *Controller) seedDir(name string) string {
	return filepath.Join(c.Config.StateRoot, "seeds", name)
}

func (c *Controller) removeSeeds(vm model.VM) error {
	return os.RemoveAll(c.seedDir(vm.Name))
}

// writeImage builds a FAT image beside dest and renames it into place.
func writeImage(dest, label string, files []fat.File) error {
	tmp := dest + ".new"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := fat.Write(tmp, label, files); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// writeSeeds regenerates the VM's seed disk and, when the guest needs one,
// its payload disk of kernel files.
func (c *Controller) writeSeeds(vm model.VM) (model.VM, error) {
	kern, err := c.kernelFor(vm)
	if err != nil {
		return vm, err
	}
	files, err := c.verifiedKernel(kern)
	if err != nil {
		return vm, err
	}
	return c.writeSeedsWith(vm, kern, files)
}

// writeSeedsWith writes the seeds for a kernel whose files are verified.
func (c *Controller) writeSeedsWith(vm model.VM, kern model.Kernel, files []kernelFile) (model.VM, error) {
	dir := c.seedDir(vm.Name)
	err := os.MkdirAll(dir, 0700)
	if err != nil {
		return vm, err
	}
	if err = os.Chmod(dir, 0700); err != nil {
		return vm, err
	}
	keys, err := c.authorizedKeys(vm)
	if err != nil {
		return vm, err
	}
	payload, err := c.payloadFiles(vm, kern, files)
	if err != nil {
		return vm, err
	}
	vm.Payload, vm.PayloadManifest = "", ""
	if len(payload) > 0 {
		vm.Payload = filepath.Join(dir, "payload.img")
		vm.PayloadManifest = kern.ManifestSHA256
		payload = append(payload, fat.File{Path: "MANIFEST", Data: []byte(kern.ManifestSHA256 + "\n")})
		if err = writeImage(vm.Payload, payloadLabel, payload); err != nil {
			return vm, err
		}
	} else if err = os.Remove(filepath.Join(dir, "payload.img")); err != nil && !os.IsNotExist(err) {
		return vm, err
	}
	seed, err := c.seedFiles(vm, kern, keys)
	if err != nil {
		return vm, err
	}
	vm.Seed = filepath.Join(dir, "seed.img")
	return vm, writeImage(vm.Seed, seedLabel, seed)
}

// payloadFiles selects what the guest installs. FreeBSD guests receive the
// kernel and modules for /boot/kernel, and their .debug files only with
// GuestDebug, with out-of-tree modules for /boot/modules; Linux guests
// receive their modules, out-of-tree ones under extra/,
// and on bhyve, which cannot boot a kernel directly, the kernel to install.
// Linux module trees contain names that differ only in case, such as
// xt_dscp.ko and xt_DSCP.ko, which FAT cannot hold, so they travel as one
// tar archive, modules/RELEASE.tar.
func (c *Controller) payloadFiles(vm model.VM, kern model.Kernel, files []kernelFile) ([]fat.File, error) {
	out := []fat.File{}
	modules := []kernelFile{}
	for _, file := range files {
		base := path.Base(file.rel)
		switch vm.GuestOS() {
		case model.FreeBSD:
			dir := "boot/kernel/"
			if file.role != "" {
				dir = "boot/modules/"
			}
			if base == "kernel" || strings.HasSuffix(base, ".ko") || (vm.GuestDebug && strings.HasSuffix(base, ".debug")) {
				out = append(out, fat.File{Path: dir + base, Source: file.abs})
			}
		case model.Linux:
			switch {
			case strings.HasPrefix(file.rel, "lib/modules/"+kern.Release+"/") && kern.Release != "":
				modules = append(modules, file)
			case vm.Hypervisor() == config.Bhyve && (file.rel == linuxKernel || file.rel == linuxInitrd):
				out = append(out, fat.File{Path: "boot/" + file.rel, Source: file.abs})
			}
		}
	}
	if len(modules) > 0 {
		archive := filepath.Join(c.seedDir(vm.Name), "modules.tar")
		if err := writeModuleArchive(archive, "lib/modules/"+kern.Release+"/", modules); err != nil {
			return nil, err
		}
		out = append(out, fat.File{Path: "modules/" + kern.Release + ".tar", Source: archive})
	}
	return out, nil
}

// writeModuleArchive writes a module tree as a tar archive with paths
// relative to the release directory.
func writeModuleArchive(dest, prefix string, files []kernelFile) (err error) {
	f, err := os.OpenFile(dest+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(dest + ".new")
		}
	}()
	tw := tar.NewWriter(f)
	for _, file := range files {
		var in *os.File
		if in, err = os.Open(file.abs); err != nil {
			return err
		}
		var info os.FileInfo
		if info, err = in.Stat(); err == nil {
			err = tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     strings.TrimPrefix(file.rel, prefix),
				Mode:     0644,
				Size:     info.Size(),
				Format:   tar.FormatPAX,
			})
		}
		if err == nil {
			_, err = io.Copy(tw, in)
		}
		_ = in.Close()
		if err != nil {
			return err
		}
	}
	if err = tw.Close(); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	return os.Rename(dest+".new", dest)
}

// networkConfig is cloud-init's network-config: the lab NIC's static
// address, and for an outbound VM the outbound NIC on DHCP, which brings
// the default route and resolver.
func (c *Controller) networkConfig(vm model.VM, prefix string) string {
	config := fmt.Sprintf("version: 2\nethernets:\n  lab:\n    match:\n      macaddress: \"%s\"\n    dhcp4: false\n    dhcp6: false\n    addresses: [\"%s/%s\"]\n", vm.MAC, vm.Address, prefix)
	if vm.Network == model.NetworkOutbound {
		config += fmt.Sprintf("  outbound:\n    match:\n      macaddress: \"%s\"\n    dhcp4: true\n    dhcp6: false\n", outboundMAC(vm))
	}
	return config
}

func (c *Controller) seedFiles(vm model.VM, kern model.Kernel, keys []string) ([]fat.File, error) {
	_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
	// cloud-init applies network-config only to a new instance, so the
	// address is part of the ID: a lab_cidr change reaches Linux guests.
	instance := vm.Name + "-" + fmt.Sprint(vm.CreatedAt) + "-" + vm.Address
	if vm.Network == model.NetworkOutbound {
		instance += "-" + model.NetworkOutbound
	}
	if kern.ManifestSHA256 != "" {
		instance += "-" + kern.ManifestSHA256[:12]
	}
	files := []fat.File{
		{Path: "meta-data", Data: []byte(fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", instance, vm.Name))},
		{Path: "network-config", Data: []byte(c.networkConfig(vm, prefix))},
	}
	if vm.GuestOS() == model.FreeBSD {
		// Read by the vmlab rc.d hook baked into FreeBSD templates.
		files = append(files, fat.File{Path: "vmlab/rc.conf", Data: []byte(c.freebsdRCConf(vm) + "\n")}, fat.File{Path: "vmlab/sshd_config", Data: []byte(c.sshdManagedSettings(vm) + "\n")})
		if proxy := c.packageProxy(vm); proxy != "" {
			// Tells the template's vmlab rc.d hook to write the pkg override.
			files = append(files, fat.File{Path: "vmlab/pkg-proxy", Data: []byte(proxy + "\n")})
		}
		// The guest installs authorized_keys whenever the seed has one, even
		// an empty one.
		if managesKeys(vm, keys) {
			files = append(files, fat.File{Path: "vmlab/authorized_keys", Data: authorizedKeysFile(keys)})
		}
		return append(files, fat.File{Path: "user-data", Data: []byte("#cloud-config\n")}), nil
	}
	script := linuxGuestScript(vm, kern, c.linuxProxyScript(vm, ""))
	files = append(files, fat.File{Path: "vmlab/linux-guest.sh", Data: []byte(script)}, fat.File{Path: "vmlab/sshd_config", Data: []byte(sshdSettings + "\n")})
	if managesKeys(vm, keys) {
		files = append(files, fat.File{Path: "vmlab/authorized_keys", Data: authorizedKeysFile(keys)})
	}
	aptHTTP := c.aptHTTP(vm)
	if aptHTTP {
		files = append(files, fat.File{Path: "vmlab/apt-http.sh", Data: []byte(c.linuxAptHTTPScript(vm, ""))})
	}
	return append(files, fat.File{Path: "user-data", Data: []byte(linuxUserData(vm, aptHTTP))}), nil
}

// linuxUserData is the cloud-init configuration for a Linux guest. The guest
// script runs from the seed volume on every boot, before services start, and
// installs root's key, the sshd settings and host keys itself: cloud-init
// writes those only on an instance's first boot and doesn't flush them, so a
// panic soon after that boot could leave the guest unreachable. With aptHTTP,
// the switch to plain-HTTP archives runs again at the end of the instance's
// first boot, after cloud-init has written apt's mirror lists.
func linuxUserData(vm model.VM, aptHTTP bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#cloud-config\nhostname: %s\npreserve_hostname: false\ndisable_root: false\nssh_pwauth: false\nssh_deletekeys: false\n", vm.Name)
	b.WriteString("bootcmd:\n  - [/bin/sh, -c, \"mkdir -p /run/vmlab/seed && mount -o ro /dev/disk/by-label/" + seedLabel + " /run/vmlab/seed && /bin/sh /run/vmlab/seed/vmlab/linux-guest.sh; umount /run/vmlab/seed\"]\n")
	if aptHTTP {
		b.WriteString("runcmd:\n  - [/bin/sh, -c, \"mkdir -p /run/vmlab/seed && mount -o ro /dev/disk/by-label/" + seedLabel + " /run/vmlab/seed && /bin/sh /run/vmlab/seed/vmlab/apt-http.sh; umount /run/vmlab/seed\"]\n")
	}
	return b.String()
}

// linuxGuestScript prepares the dump disk, installs payload modules and, on
// bhyve, installs the delivered kernel and reboots into it once. Every value
// is validated at VM creation, so it can be embedded in the script.
func linuxGuestScript(vm model.VM, kern model.Kernel, proxy string) string {
	kdump := vm.DumpMethodName() == model.DumpKdump
	install := vm.Hypervisor() == config.Bhyve && vm.Payload != ""
	return fmt.Sprintf(`#!/bin/sh
# Generated by vmlab for VM %[1]s. Runs from the seed volume at every boot.
set -u
release=%[2]q
kdump=%[3]t
install=%[4]t
payload=/dev/disk/by-label/%[5]s
dump=/dev/disk/by-id/virtio-%[6]s
here=$(dirname "$0")
# SSH. This runs before sshd at every boot and flushes what it writes, so a
# panic or hard reset soon after the first boot can't leave the guest without
# host keys, root's key or sshd settings. Host keys are made once per
# instance, so clones of one template still differ, and again if one is
# empty.
instance=$(sed -n 's/^instance-id: //p' "$here/../meta-data" 2>/dev/null)
renew=false
[ -n "$instance" ] && [ "$instance" != "$(cat /var/lib/vmlab/host-keys 2>/dev/null)" ] && renew=true
for k in /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub; do
	[ -e "$k" ] && [ ! -s "$k" ] && renew=true
done
$renew && rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub
ssh-keygen -A >/dev/null 2>&1 || :
if $renew && [ -n "$instance" ]; then
	sync
	mkdir -p /var/lib/vmlab && echo "$instance" > /var/lib/vmlab/host-keys
fi
if [ -f "$here/authorized_keys" ]; then
	install -d -m 0700 /root/.ssh
	cmp -s "$here/authorized_keys" /root/.ssh/authorized_keys || install -m 0600 "$here/authorized_keys" /root/.ssh/authorized_keys
fi
install -d -m 0755 /etc/ssh/sshd_config.d
cmp -s "$here/sshd_config" /etc/ssh/sshd_config.d/50-vmlab.conf || install -m 0644 "$here/sshd_config" /etc/ssh/sshd_config.d/50-vmlab.conf
if $kdump && [ -e "$dump" ]; then
	if ! blkid "$dump" >/dev/null 2>&1; then
		# No journal or newer ext4 features: a FreeBSD host mounts this
		# with ext2fs, which refuses a dirty journal (needs_recovery).
		mkfs.ext4 -q -F -L vmlab-dump -O ^has_journal,^metadata_csum_seed,^orphan_file "$dump"
	fi
	mkdir -p /var/crash
	mountpoint -q /var/crash || mount "$dump" /var/crash
	grep -q 'LABEL=vmlab-dump' /etc/fstab || echo 'LABEL=vmlab-dump /var/crash ext4 defaults,nofail 0 2' >> /etc/fstab
	[ -f /etc/default/kdump-tools ] && sed -i 's/^#*USE_KDUMP=.*/USE_KDUMP=1/; s|^#*KDUMP_COREDIR=.*|KDUMP_COREDIR=/var/crash|' /etc/default/kdump-tools
	[ -f /etc/kdump.conf ] && { grep -q '^path ' /etc/kdump.conf && sed -i 's|^path .*|path /var/crash|' /etc/kdump.conf || echo 'path /var/crash' >> /etc/kdump.conf; }
fi
%[9]s
sync
[ -e "$payload" ] || exit 0
mkdir -p /run/vmlab/payload
mount -o ro "$payload" /run/vmlab/payload || exit 0
manifest=$(cat /run/vmlab/payload/MANIFEST 2>/dev/null)
modules="/lib/modules/$release"
if [ -n "$release" ] && [ -f "/run/vmlab/payload/modules/$release.tar" ] &&
	{ [ -z "$manifest" ] || [ "$manifest" != "$(cat "$modules/.vmlab-manifest" 2>/dev/null)" ]; }; then
	# On QEMU vmlabd has usually written this tree into an ext2/3/4 root
	# before boot, with the same marker, so this runs only for other roots,
	# hosts without e2fsprogs and bhyve. A panic or hard reset soon after
	# boot must not catch a half-written module tree: the guest needs it,
	# vfat included, to read this seed. The new tree is flushed before it
	# replaces the old one, and the marker that skips an unchanged set on
	# later boots is written last.
	rm -rf "$modules.vmlab-new" "$modules.vmlab-old"
	mkdir -p "$modules.vmlab-new" &&
		tar -xf "/run/vmlab/payload/modules/$release.tar" -C "$modules.vmlab-new" &&
		sync &&
		{ [ ! -e "$modules" ] || mv "$modules" "$modules.vmlab-old"; } &&
		mv "$modules.vmlab-new" "$modules" &&
		depmod -a "$release" &&
		sync &&
		echo "$manifest" > "$modules/.vmlab-manifest" &&
		sync &&
		rm -rf "$modules.vmlab-old"
fi
if $kdump && [ -x /etc/kernel/postinst.d/kdump-tools ] && [ ! -e "/var/lib/kdump/initrd.img-$(uname -r)" ]; then
	/etc/kernel/postinst.d/kdump-tools "$(uname -r)" "/boot/vmlinuz-$(uname -r)"
fi
# On bhyve, which cannot boot a kernel directly, the delivered kernel is
# installed in /boot and made the boot loader's default. The guest then
# reboots once into it, marking the reboot on its dump disk so the supervisor
# continues the VM; any unmarked reboot, such as after a panic, ends it. A
# rebuild usually keeps its release, so the kernel's manifest, recorded
# before the reboot, decides whether the running kernel is the delivered one.
kernel_marker=/var/lib/vmlab/kernel-manifest
if $install && [ -n "$release" ] && [ -f /run/vmlab/payload/boot/bzImage ] &&
	{ [ "$(uname -r)" != "$release" ] || [ "$manifest" != "$(cat "$kernel_marker" 2>/dev/null)" ]; }; then
	install -m 0644 /run/vmlab/payload/boot/bzImage "/boot/vmlinuz-$release"
	initrd="/boot/initrd.img-$release"
	command -v update-initramfs >/dev/null || initrd="/boot/initramfs-$release.img"
	if [ -f /run/vmlab/payload/boot/initrd ]; then
		install -m 0644 /run/vmlab/payload/boot/initrd "$initrd"
	elif command -v update-initramfs >/dev/null; then
		update-initramfs -c -k "$release" || update-initramfs -u -k "$release"
	elif command -v dracut >/dev/null; then
		dracut -f "$initrd" "$release"
	fi
	if $kdump && [ -x /etc/kernel/postinst.d/kdump-tools ]; then
		/etc/kernel/postinst.d/kdump-tools "$release" "/boot/vmlinuz-$release"
	fi
	extra=%[7]q
	if $kdump && ! grep -q 'crashkernel=' /proc/cmdline; then
		extra="$extra crashkernel=256M"
	fi
	default=false
	if command -v grubby >/dev/null; then
		grubby --info="/boot/vmlinuz-$release" >/dev/null 2>&1 ||
			grubby --add-kernel="/boot/vmlinuz-$release" --initrd="$initrd" --title="vmlab $release" --copy-default
		[ -z "${extra# }" ] || grubby --update-kernel="/boot/vmlinuz-$release" --args="$extra"
		grubby --set-default="/boot/vmlinuz-$release" && default=true
	elif command -v update-grub >/dev/null && command -v grub-set-default >/dev/null; then
		mkdir -p /etc/default/grub.d
		{
			echo 'GRUB_DEFAULT=saved'
			echo "GRUB_CMDLINE_LINUX=\"\$GRUB_CMDLINE_LINUX $extra\""
		} > /etc/default/grub.d/90-vmlab.cfg
		update-grub
		pattern=$(printf '%%s' "$release" | sed 's/[][\\.*^$+?(){}|/]/\\&/g')
		entry=$(grep -oE "gnulinux-$pattern-advanced-[^']+" /boot/grub/grub.cfg | head -n 1)
		menu=$(grep -oE "gnulinux-advanced-[^']+" /boot/grub/grub.cfg | head -n 1)
		if [ -n "$entry" ]; then
			[ -n "$menu" ] && entry="$menu>$entry"
			grub-set-default "$entry" && default=true
		fi
	fi
	# The reboot marker goes on the dump disk, which kdump keeps mounted at
	# /var/crash: kernels built without CONFIG_BLK_DEV_WRITE_MOUNTED refuse
	# writes to a mounted device, so unmount it first. An unmarked reboot
	# would end the VM, so without the marker the guest stays up, and
	# records the kernel as installed only once the marker is written.
	if ! $default; then
		echo "vmlab: could not make kernel $release the boot default; staying on $(uname -r)" > /dev/console
	elif { ! mountpoint -q /var/crash || umount /var/crash; } &&
		printf '%[8]s %%s\n' "$release" | dd of="$dump" bs=512 count=1 conv=sync 2>/dev/console && sync; then
		echo "vmlab: rebooting into kernel $release" > /dev/console
		mkdir -p "${kernel_marker%%/*}" && echo "$manifest" > "$kernel_marker"
		sync
		umount /run/vmlab/payload
		systemctl reboot || reboot
		exit 0
	else
		echo "vmlab: could not mark the reboot on $dump; staying on $(uname -r)" > /dev/console
		$kdump && { mountpoint -q /var/crash || mount "$dump" /var/crash; }
	fi
fi
umount /run/vmlab/payload
exit 0
`, vm.Name, kern.Release, kdump, install, payloadLabel, dumpSerial, vm.KernelArgs, supervisor.RebootMarker, proxy)
}

// Linux kernel layout.
const (
	linuxKernel = "bzImage"
	linuxDebug  = "vmlinux"
	linuxInitrd = "initrd"
)

type linuxBootPlan struct{ kernel, initrd, cmdline string }

// linuxBoot plans QEMU direct kernel boot for a Linux guest; other guests
// boot from their disk through UEFI.
func (c *Controller) linuxBoot(vm model.VM) (linuxBootPlan, error) {
	var boot linuxBootPlan
	if vm.GuestOS() != model.Linux || vm.Hypervisor() != config.QEMU {
		return boot, nil
	}
	kern, err := c.kernelFor(vm)
	if err != nil {
		return boot, err
	}
	for _, f := range kern.Files {
		switch f.Path {
		case linuxInitrd:
			boot.initrd = c.blob(f.SHA256)
		case linuxKernel:
			boot.kernel = c.blob(f.SHA256)
		}
	}
	if boot.kernel == "" {
		return boot, fmt.Errorf("kernel %s has no %s", kern.Name, linuxKernel)
	}
	// panic=10 reboots, and so stops the VM, when no pvpanic driver pauses
	// the guest first.
	args := []string{"root=" + vm.RootDevice, "ro", "console=ttyS0,115200", "panic=10"}
	if vm.DumpMethodName() == model.DumpKdump {
		args = append(args, "crashkernel=256M")
	}
	if vm.KernelArgs != "" {
		args = append(args, vm.KernelArgs)
	}
	boot.cmdline = strings.Join(args, " ")
	return boot, nil
}

// rebootFlags allow one provisioning reboot for a guest that installs its
// kernel from the payload disk and boots it through its own boot loader: a
// FreeBSD guest with seed provisioning, or a Linux guest on bhyve, which
// cannot boot a kernel directly. The guest marks that reboot on its dump
// disk; any other reboot ends the VM.
func rebootFlags(_ *Controller, vm model.VM) []string {
	installs := vm.GuestOS() == model.FreeBSD && vm.Provisioning() == model.ProvisionSeed ||
		vm.GuestOS() == model.Linux && vm.Hypervisor() == config.Bhyve
	if installs && vm.Payload != "" {
		return []string{"--reboots", "1", "--reboot-disk", vm.DumpDevice}
	}
	return nil
}
