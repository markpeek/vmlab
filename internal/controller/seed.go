package controller

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/fat"
	"vmlab/internal/model"
	"vmlab/internal/store"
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
	payload := c.payloadFiles(v, symbols, files)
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
// kernel and modules for /boot/kernel; Linux guests receive their modules,
// and on bhyve, which cannot boot a kernel directly, the kernel to kexec.
func (c *Controller) payloadFiles(v model.VM, s model.SymbolSet, files []symbolFile) []fat.File {
	out := []fat.File{}
	for _, f := range files {
		base := path.Base(f.rel)
		switch v.GuestOS() {
		case model.FreeBSD:
			if base == "kernel" || strings.HasSuffix(base, ".ko") {
				out = append(out, fat.File{Path: "boot/kernel/" + base, Source: f.abs})
			}
		case model.Linux:
			switch {
			case strings.HasPrefix(f.rel, "lib/modules/"):
				out = append(out, fat.File{Path: f.rel, Source: f.abs})
			case v.Hypervisor() == config.Bhyve && (f.rel == linuxKernel || f.rel == linuxInitrd):
				out = append(out, fat.File{Path: "boot/" + f.rel, Source: f.abs})
			}
		}
	}
	return out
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
		files = append(files, fat.File{Path: "vmlab/rc.conf", Data: []byte(c.freebsdRCConf(v) + "\n")}, fat.File{Path: "vmlab/sshd_config", Data: []byte(sshdSettings + "\n")})
		if key != "" {
			files = append(files, fat.File{Path: "vmlab/authorized_keys", Data: []byte(key + "\n")})
		}
		return append(files, fat.File{Path: "user-data", Data: []byte("#cloud-config\n")}), nil
	}
	script := linuxGuestScript(v, s)
	files = append(files, fat.File{Path: "vmlab/linux-guest.sh", Data: []byte(script)}, fat.File{Path: "user-data", Data: []byte(linuxUserData(v, key))})
	return files, nil
}

// linuxUserData is the cloud-init configuration for a Linux guest. The guest
// script runs from the seed volume on every boot, before services start.
func linuxUserData(v model.VM, key string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#cloud-config\nhostname: %s\npreserve_hostname: false\ndisable_root: false\nssh_pwauth: false\n", v.Name)
	if key != "" {
		fmt.Fprintf(&b, "ssh_authorized_keys:\n  - %q\n", key)
	}
	b.WriteString("write_files:\n  - path: /etc/ssh/sshd_config.d/50-vmlab.conf\n    permissions: \"0644\"\n    content: |\n")
	for _, line := range strings.Split(sshdSettings, "\n") {
		fmt.Fprintf(&b, "      %s\n", line)
	}
	if key != "" {
		fmt.Fprintf(&b, "  - path: /root/.ssh/authorized_keys\n    permissions: \"0600\"\n    content: %q\n", key+"\n")
	}
	b.WriteString("bootcmd:\n  - [/bin/sh, -c, \"mkdir -p /run/vmlab/seed && mount -o ro /dev/disk/by-label/" + seedLabel + " /run/vmlab/seed && /bin/sh /run/vmlab/seed/vmlab/linux-guest.sh; umount /run/vmlab/seed\"]\n")
	return b.String()
}

// linuxGuestScript prepares the dump disk, installs payload modules and, on
// bhyve, kexecs into the delivered kernel. Every value is validated at VM
// creation, so it can be embedded in the script.
func linuxGuestScript(v model.VM, s model.SymbolSet) string {
	kdump := v.DumpMethodName() == model.DumpKdump
	kexec := v.Hypervisor() == config.Bhyve && v.Payload != ""
	return fmt.Sprintf(`#!/bin/sh
# Generated by vmlab for VM %[1]s. Runs from the seed volume at every boot.
set -u
release=%[2]q
kdump=%[3]t
kexec=%[4]t
payload=/dev/disk/by-label/%[5]s
dump=/dev/disk/by-id/virtio-%[6]s
if $kdump && [ -e "$dump" ]; then
	if ! blkid "$dump" >/dev/null 2>&1; then
		mkfs.ext4 -q -F -L vmlab-dump "$dump"
	fi
	mkdir -p /var/crash
	mountpoint -q /var/crash || mount "$dump" /var/crash
	grep -q 'LABEL=vmlab-dump' /etc/fstab || echo 'LABEL=vmlab-dump /var/crash ext4 defaults,nofail 0 2' >> /etc/fstab
	[ -f /etc/default/kdump-tools ] && sed -i 's/^#*USE_KDUMP=.*/USE_KDUMP=1/; s|^#*KDUMP_COREDIR=.*|KDUMP_COREDIR=/var/crash|' /etc/default/kdump-tools
	[ -f /etc/kdump.conf ] && { grep -q '^path ' /etc/kdump.conf && sed -i 's|^path .*|path /var/crash|' /etc/kdump.conf || echo 'path /var/crash' >> /etc/kdump.conf; }
fi
[ -e "$payload" ] || exit 0
mkdir -p /run/vmlab/payload
mount -o ro "$payload" /run/vmlab/payload || exit 0
if [ -n "$release" ] && [ -d "/run/vmlab/payload/lib/modules/$release" ]; then
	rm -rf "/lib/modules/$release.vmlab-new"
	cp -R "/run/vmlab/payload/lib/modules/$release" "/lib/modules/$release.vmlab-new" &&
		rm -rf "/lib/modules/$release" &&
		mv "/lib/modules/$release.vmlab-new" "/lib/modules/$release" &&
		depmod -a "$release"
fi
if $kexec && [ "$(uname -r)" != "$release" ] && [ -f /run/vmlab/payload/boot/bzImage ]; then
	cmdline=$(sed 's/BOOT_IMAGE=[^ ]* //' /proc/cmdline)
	$kdump && case "$cmdline" in *crashkernel=*) ;; *) cmdline="$cmdline crashkernel=256M" ;; esac
	initrd=
	[ -f /run/vmlab/payload/boot/initrd ] && initrd=--initrd=/run/vmlab/payload/boot/initrd
	echo "vmlab: switching to kernel $release with kexec" > /dev/console
	kexec -l /run/vmlab/payload/boot/bzImage $initrd --append="$cmdline %[7]s" && { systemctl kexec || kexec -e; }
fi
umount /run/vmlab/payload
exit 0
`, v.Name, s.Release, kdump, kexec, payloadLabel, dumpSerial, v.KernelArgs)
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

// rebootFlags allow one guest reboot when a FreeBSD guest must install a
// new kernel from its payload disk; otherwise a reboot ends the VM.
func rebootFlags(c *Controller, v model.VM) []string {
	if v.GuestOS() == model.FreeBSD && v.Provisioning() == model.ProvisionSeed && v.Payload != "" && v.PayloadInstalled != v.PayloadManifest {
		return []string{"--reboots", "1"}
	}
	return nil
}
