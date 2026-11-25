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
	"vmlab/internal/store"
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

func (c *Controller) removeSeeds(v model.VM) error {
	return os.RemoveAll(c.seedDir(v.Name))
}

// symbolFile is a verified file of a registered symbol set.
type symbolFile struct{ rel, abs string }

// verifiedSymbols returns a symbol set's files after checking each against
// its recorded hash, so a tampered store cannot reach a guest or analyzer.
func (c *Controller) verifiedSymbols(s model.SymbolSet) ([]symbolFile, error) {
	if e := config.Name(s.Name); e != nil {
		return nil, e
	}
	if s.StoredAt != filepath.Join(c.Config.StateRoot, "symbol-files", s.Name) {
		return nil, fmt.Errorf("invalid symbol storage")
	}
	out := []symbolFile{}
	for _, f := range s.Files {
		if !filepath.IsLocal(f.Path) {
			return nil, fmt.Errorf("unsafe symbol path")
		}
		abs := filepath.Join(s.StoredAt, f.Path)
		hash, e := hashFile(abs)
		if e != nil {
			return nil, e
		}
		if hash != f.SHA256 {
			return nil, fmt.Errorf("symbol checksum mismatch: %s", abs)
		}
		out = append(out, symbolFile{filepath.ToSlash(f.Path), abs})
	}
	return out, nil
}

func (c *Controller) symbolsFor(v model.VM) (model.SymbolSet, error) {
	var s model.SymbolSet
	return s, store.Read(c.path("symbols", v.Symbols), &s)
}

// writeImage builds a FAT image beside dest and renames it into place.
func writeImage(dest, label string, files []fat.File) error {
	tmp := dest + ".new"
	if e := os.Remove(tmp); e != nil && !os.IsNotExist(e) {
		return e
	}
	if e := fat.Write(tmp, label, files); e != nil {
		return e
	}
	return os.Rename(tmp, dest)
}

// writeSeeds regenerates the VM's seed disk and, when the guest needs one,
// its payload disk of kernel files.
func (c *Controller) writeSeeds(v model.VM) (model.VM, error) {
	symbols, e := c.symbolsFor(v)
	if e != nil {
		return v, e
	}
	files, e := c.verifiedSymbols(symbols)
	if e != nil {
		return v, e
	}
	dir := c.seedDir(v.Name)
	if e = os.MkdirAll(dir, 0700); e != nil {
		return v, e
	}
	if e = os.Chmod(dir, 0700); e != nil {
		return v, e
	}
	key := ""
	if c.Config.SSHAuthorizedKey != "" {
		if key, e = c.authorizedKey(); e != nil {
			return v, e
		}
	}
	payload, e := c.payloadFiles(v, symbols, files)
	if e != nil {
		return v, e
	}
	v.Payload, v.PayloadManifest = "", ""
	if len(payload) > 0 {
		v.Payload = filepath.Join(dir, "payload.img")
		v.PayloadManifest = symbols.ManifestSHA256
		payload = append(payload, fat.File{Path: "MANIFEST", Data: []byte(symbols.ManifestSHA256 + "\n")})
		if e = writeImage(v.Payload, payloadLabel, payload); e != nil {
			return v, e
		}
	} else if e = os.Remove(filepath.Join(dir, "payload.img")); e != nil && !os.IsNotExist(e) {
		return v, e
	}
	seed, e := c.seedFiles(v, symbols, key)
	if e != nil {
		return v, e
	}
	v.Seed = filepath.Join(dir, "seed.img")
	return v, writeImage(v.Seed, seedLabel, seed)
}

// payloadFiles selects what the guest installs. FreeBSD guests receive the
// kernel and modules for /boot/kernel, and their .debug files only with
// GuestDebug; Linux guests receive their modules,
// and on bhyve, which cannot boot a kernel directly, the kernel to install.
// Linux module trees contain names that differ only in case, such as
// xt_dscp.ko and xt_DSCP.ko, which FAT cannot hold, so they travel as one
// tar archive, modules/RELEASE.tar.
func (c *Controller) payloadFiles(v model.VM, s model.SymbolSet, files []symbolFile) ([]fat.File, error) {
	out := []fat.File{}
	modules := []symbolFile{}
	for _, f := range files {
		base := path.Base(f.rel)
		switch v.GuestOS() {
		case model.FreeBSD:
			if base == "kernel" || strings.HasSuffix(base, ".ko") || (v.GuestDebug && strings.HasSuffix(base, ".debug")) {
				out = append(out, fat.File{Path: "boot/kernel/" + base, Source: f.abs})
			}
		case model.Linux:
			switch {
			case strings.HasPrefix(f.rel, "lib/modules/"+s.Release+"/") && s.Release != "":
				modules = append(modules, f)
			case v.Hypervisor() == config.Bhyve && (f.rel == linuxKernel || f.rel == linuxInitrd):
				out = append(out, fat.File{Path: "boot/" + f.rel, Source: f.abs})
			}
		}
	}
	if len(modules) > 0 {
		archive := filepath.Join(c.seedDir(v.Name), "modules.tar")
		if e := writeModuleArchive(archive, "lib/modules/"+s.Release+"/", modules); e != nil {
			return nil, e
		}
		out = append(out, fat.File{Path: "modules/" + s.Release + ".tar", Source: archive})
	}
	return out, nil
}

// writeModuleArchive writes a module tree as a tar archive with paths
// relative to the release directory.
func writeModuleArchive(dest, prefix string, files []symbolFile) (err error) {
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
	for _, m := range files {
		in, e := os.Open(m.abs)
		if e != nil {
			return e
		}
		info, e := in.Stat()
		if e == nil {
			e = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: strings.TrimPrefix(m.rel, prefix), Mode: 0644, Size: info.Size(), Format: tar.FormatPAX})
		}
		if e == nil {
			_, e = io.Copy(tw, in)
		}
		_ = in.Close()
		if e != nil {
			return e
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

func (c *Controller) seedFiles(v model.VM, s model.SymbolSet, key string) ([]fat.File, error) {
	_, prefix, _ := strings.Cut(c.Config.LabCIDR, "/")
	instance := v.Name + "-" + fmt.Sprint(v.CreatedAt)
	if s.ManifestSHA256 != "" {
		instance += "-" + s.ManifestSHA256[:12]
	}
	files := []fat.File{
		{Path: "meta-data", Data: []byte(fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", instance, v.Name))},
		{Path: "network-config", Data: []byte(fmt.Sprintf("version: 2\nethernets:\n  lab:\n    match:\n      macaddress: \"%s\"\n    dhcp4: false\n    dhcp6: false\n    addresses: [\"%s/%s\"]\n", v.MAC, v.Address, prefix))},
	}
	if v.GuestOS() == model.FreeBSD {
		// Read by the vmlab rc.d hook baked into FreeBSD templates.
		files = append(files, fat.File{Path: "vmlab/rc.conf", Data: []byte(c.freebsdRCConf(v) + "\n")}, fat.File{Path: "vmlab/sshd_config", Data: []byte(c.sshdManagedSettings() + "\n")})
		if c.Config.GuestProxy != "" {
			// Tells the template's vmlab rc.d hook to write the pkg override.
			files = append(files, fat.File{Path: "vmlab/pkg-proxy", Data: []byte(c.Config.ProxyURL() + "\n")})
		}
		if key != "" {
			files = append(files, fat.File{Path: "vmlab/authorized_keys", Data: []byte(key + "\n")})
		}
		return append(files, fat.File{Path: "user-data", Data: []byte("#cloud-config\n")}), nil
	}
	script := linuxGuestScript(v, s, c.linuxProxyScript(""))
	files = append(files, fat.File{Path: "vmlab/linux-guest.sh", Data: []byte(script)}, fat.File{Path: "vmlab/sshd_config", Data: []byte(sshdSettings + "\n")})
	if key != "" {
		files = append(files, fat.File{Path: "vmlab/authorized_keys", Data: []byte(key + "\n")})
	}
	aptHTTP := c.Config.GuestProxy != "" && c.Config.GuestProxyAptHTTP
	if aptHTTP {
		files = append(files, fat.File{Path: "vmlab/apt-http.sh", Data: []byte(c.linuxAptHTTPScript(""))})
	}
	return append(files, fat.File{Path: "user-data", Data: []byte(linuxUserData(v, aptHTTP))}), nil
}

// linuxUserData is the cloud-init configuration for a Linux guest. The guest
// script runs from the seed volume on every boot, before services start, and
// installs root's key, the sshd settings and host keys itself: cloud-init
// writes those only on an instance's first boot and doesn't flush them, so a
// panic soon after that boot could leave the guest unreachable. With aptHTTP,
// the switch to plain-HTTP archives runs again at the end of the instance's
// first boot, after cloud-init has written apt's mirror lists.
func linuxUserData(v model.VM, aptHTTP bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#cloud-config\nhostname: %s\npreserve_hostname: false\ndisable_root: false\nssh_pwauth: false\nssh_deletekeys: false\n", v.Name)
	b.WriteString("bootcmd:\n  - [/bin/sh, -c, \"mkdir -p /run/vmlab/seed && mount -o ro /dev/disk/by-label/" + seedLabel + " /run/vmlab/seed && /bin/sh /run/vmlab/seed/vmlab/linux-guest.sh; umount /run/vmlab/seed\"]\n")
	if aptHTTP {
		b.WriteString("runcmd:\n  - [/bin/sh, -c, \"mkdir -p /run/vmlab/seed && mount -o ro /dev/disk/by-label/" + seedLabel + " /run/vmlab/seed && /bin/sh /run/vmlab/seed/vmlab/apt-http.sh; umount /run/vmlab/seed\"]\n")
	}
	return b.String()
}

// linuxGuestScript prepares the dump disk, installs payload modules and, on
// bhyve, installs the delivered kernel and reboots into it once. Every value
// is validated at VM creation, so it can be embedded in the script.
func linuxGuestScript(v model.VM, s model.SymbolSet, proxy string) string {
	kdump := v.DumpMethodName() == model.DumpKdump
	install := v.Hypervisor() == config.Bhyve && v.Payload != ""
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
	# A panic or hard reset soon after boot must not catch a half-written
	# module tree: the guest needs it, vfat included, to read this seed. The
	# new tree is flushed before it replaces the old one, and the marker that
	# skips an unchanged set on later boots is written last.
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
# continues the VM; any unmarked reboot, such as after a panic, ends it.
if $install && [ -n "$release" ] && [ -f /run/vmlab/payload/boot/bzImage ] && [ "$(uname -r)" != "$release" ]; then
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
	if $default; then
		echo "vmlab: rebooting into kernel $release" > /dev/console
		printf '%[8]s %%s\n' "$release" | dd of="$dump" bs=512 count=1 conv=sync 2>/dev/null
		sync
		umount /run/vmlab/payload
		systemctl reboot || reboot
		exit 0
	fi
	echo "vmlab: could not make kernel $release the boot default; staying on $(uname -r)" > /dev/console
fi
umount /run/vmlab/payload
exit 0
`, v.Name, s.Release, kdump, install, payloadLabel, dumpSerial, v.KernelArgs, supervisor.RebootMarker, proxy)
}

// Linux symbol set layout.
const (
	linuxKernel = "bzImage"
	linuxDebug  = "vmlinux"
	linuxInitrd = "initrd"
)

type linuxBootPlan struct{ kernel, initrd, cmdline string }

// linuxBoot plans QEMU direct kernel boot for a Linux guest; other guests
// boot from their disk through UEFI.
func (c *Controller) linuxBoot(v model.VM) (linuxBootPlan, error) {
	var b linuxBootPlan
	if v.GuestOS() != model.Linux || v.Hypervisor() != config.QEMU {
		return b, nil
	}
	s, e := c.symbolsFor(v)
	if e != nil {
		return b, e
	}
	for _, f := range s.Files {
		switch f.Path {
		case linuxKernel:
			b.kernel = filepath.Join(s.StoredAt, f.Path)
		case linuxInitrd:
			b.initrd = filepath.Join(s.StoredAt, f.Path)
		}
	}
	if b.kernel == "" {
		return b, fmt.Errorf("symbol set %s has no %s", s.Name, linuxKernel)
	}
	// panic=10 reboots, and so stops the VM, when no pvpanic driver pauses
	// the guest first.
	args := []string{"root=" + v.RootDevice, "ro", "console=ttyS0,115200", "panic=10"}
	if v.DumpMethodName() == model.DumpKdump {
		args = append(args, "crashkernel=256M")
	}
	if v.KernelArgs != "" {
		args = append(args, v.KernelArgs)
	}
	b.cmdline = strings.Join(args, " ")
	return b, nil
}

// rebootFlags allow one provisioning reboot for a guest that installs its
// kernel from the payload disk and boots it through its own boot loader: a
// FreeBSD guest with seed provisioning, or a Linux guest on bhyve, which
// cannot boot a kernel directly. The guest marks that reboot on its dump
// disk; any other reboot ends the VM.
func rebootFlags(_ *Controller, v model.VM) []string {
	installs := v.GuestOS() == model.FreeBSD && v.Provisioning() == model.ProvisionSeed ||
		v.GuestOS() == model.Linux && v.Hypervisor() == config.Bhyve
	if installs && v.Payload != "" {
		return []string{"--reboots", "1", "--reboot-disk", v.DumpDevice}
	}
	return nil
}
