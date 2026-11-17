# Linux templates

Linux guests are always prepared with a seed disk. vmlab never mounts or
edits a Linux root file system.

## Template requirements

- An amd64 UEFI disk image with cloud-init's NoCloud data source enabled.
  Distribution "generic cloud" images, such as Debian `genericcloud`, Ubuntu
  cloud images and Fedora Cloud, work as shipped.
- `openssh-server`.
- The root file system named by `--root-device` at import. For QEMU direct
  kernel boot this is the `root=` argument, such as `/dev/vda1` or
  `LABEL=rootfs`.
- For `--dump-method kdump`: `kdump-tools` (Debian/Ubuntu) or `kexec-tools`
  (Fedora), installed in advance, because lab guests have no internet access.
- For guests on bhyve: `kexec-tools`, used to switch into the delivered
  kernel without a reboot, which would end a bhyve VM.

```sh
vmlab template import debian /var/tmp/vmlab-imports/debian-13-genericcloud-amd64.raw \
    --guest-os linux --root-device /dev/vda1
```

## Kernels and symbols

Register a kernel build tree after installing modules into it:

```sh
make -j"$(nproc)" bzImage modules
make modules_install INSTALL_MOD_PATH="$PWD"
vmlab symbols register mykernel "$PWD" --guest-os linux --kind host-build
```

The symbol set keeps `bzImage`, `vmlinux` (with debug info), `System.map`,
`.config` and `lib/modules/RELEASE`. A `--kind bundle` directory holds the
same files at its top level (`bzImage` or `vmlinuz`, `vmlinux`, and
optionally `System.map`, `config`, `initrd`, `release` and `lib/modules`).

For QEMU's direct kernel boot without an initrd, build the root disk's
drivers into the kernel (`CONFIG_VIRTIO_BLK=y`, `CONFIG_EXT4_FS=y` or the
template's file system), and include `CONFIG_PVPANIC=y`,
`CONFIG_PVPANIC_MMIO=y` so a panic pauses the VM for a memory dump.

## What the seed does at every boot

cloud-init applies the hostname, root's authorized key, an sshd drop-in and
a static address matched by MAC. Its `bootcmd` then runs
`vmlab/linux-guest.sh` from the seed disk, which:

1. for kdump, formats the dump disk (`/dev/disk/by-id/virtio-vmlab-dump`)
   as ext4 the first time, mounts it at `/var/crash` and points
   kdump-tools or kexec-tools there;
2. installs `lib/modules/RELEASE` from the payload disk (label `VMLABPAYLD`)
   and runs `depmod`;
3. on bhyve, installs the delivered kernel as `/boot/vmlinuz-RELEASE`, builds
   an initrd with update-initramfs or dracut when none is delivered, and
   kexecs into it if it is not already running.

The dump disk is created as ext4 without a journal, so a FreeBSD host can
mount it with ext2fs even after an unclean stop. kdump-tools writes
makedumpfile's flattened format; collection keeps that file and adds a
reassembled `dump.STAMP.kdump` that crash reads.

Known issue: under nested virtualization (bhyve inside KVM), kexec into a
different kernel triple-faulted on the third boot of a VM in testing; the
first two boots worked. With the template's own kernel as the symbol set, no
kexec happens and the full workflow passes. Prefer that, or a bare-metal
bhyve host, until this is understood.

## Crash capture

| Host | Default | Alternative |
|------|---------|-------------|
| QEMU | `guest-memory`: pvpanic pauses the panicked guest. `run collect` saves its memory as a kdump file with QMP and then stops it | `kdump` |
| bhyve | `kdump`: the capture kernel writes `/var/crash/STAMP/dump.STAMP` to the dump disk. `run collect` copies it after the VM stops | — |

`run analyze` runs `crash` with the symbol set's `vmlinux` and modules.
