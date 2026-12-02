# Linux templates

Linux guests are always prepared with a seed disk. vmlab never mounts a
Linux root file system. On QEMU it does write one thing into an ext2, ext3
or ext4 root before each boot: the kernel's module tree (see
[Modules](#modules)).

## Template requirements

- An amd64 UEFI disk image with cloud-init's NoCloud data source enabled.
  Distribution cloud images, such as Debian's, Ubuntu cloud images and Fedora
  Cloud, boot as shipped. Pick the flavour by the features the guest needs;
  see [Image flavours](#image-flavours).
- `openssh-server`.
- The root file system named by `--root-device` at import. For QEMU direct
  kernel boot this is the `root=` argument, such as `/dev/vda1` or
  `LABEL=rootfs`.
- For `--dump-method kdump`, the default on bhyve: `kdump-tools`
  (Debian/Ubuntu) or `kexec-tools` (Fedora), installed in the image in
  advance, or through the package proxy (`guest_proxy`, see "Guest package
  access" in `docs/03-user-guide.md`), because lab guests have no other
  network access. Debian's cloud images don't include `kdump-tools`; without
  it a panic leaves no dump.
- For guests on bhyve: GRUB with `update-grub` and `grub-set-default`
  (Debian/Ubuntu) or `grubby` (Fedora), to make the delivered kernel the
  default before the provisioning reboot.

### Image flavours

A VM boots its kernel's kernel rather than the template's own (on bhyve,
once the bundle names its release through `lib/modules/RELEASE` or a
`release` file). What `--share-9p` needs is therefore a delivered kernel built with
`CONFIG_9P_FS` and `CONFIG_NET_9P_VIRTIO`. The image flavour matters because
a bundle is usually made from the same distribution kernel package as the
image:

| Debian flavour | Kernel package | 9P | Notes |
|---|---|---|---|
| `generic` (`debian-13-generic-amd64.raw`) | `linux-image-amd64` | built | Recommended. Make the bundle from `linux-image-amd64` and its `-dbg` package. |
| `genericcloud` | `linux-image-cloud-amd64` | not built | A bundle made from this kernel can't use `--share-9p`. |

Pair a kernel with an image of the same distribution release, so its modules
match the image's userland. Ubuntu and Fedora flavours have not been checked
yet.

```sh
vmlab template import debian /var/tmp/vmlab-imports/debian-13-generic-amd64.raw \
    --guest-os linux --root-device /dev/vda1
```

## Kernels

Register a kernel build tree after installing modules into it:

```sh
make -j"$(nproc)" bzImage modules
make modules_install INSTALL_MOD_PATH="$PWD"
vmlab kernel register mykernel "$PWD" --guest-os linux --kind build
```

The kernel keeps `bzImage`, `vmlinux` (with debug info), `System.map`,
`.config` and `lib/modules/RELEASE`; a module tree without `modules.dep` (as
unpacked from a distribution `.deb`) works as is. A `--kind bundle` directory holds the
same files at its top level (`bzImage` or `vmlinuz`, `vmlinux`, and
optionally `System.map`, `config`, `initrd`, `release` and `lib/modules`).

For QEMU's direct kernel boot without an initrd, build the root disk's
drivers into the kernel (`CONFIG_VIRTIO_BLK=y`, `CONFIG_EXT4_FS=y` or the
template's file system), and include `CONFIG_PVPANIC=y`,
`CONFIG_PVPANIC_MMIO=y` so a panic pauses the VM for a memory dump.

## Modules

A guest needs its kernel's modules before init starts: udev, modules-load
and fstab (vfat for `/boot/efi`) load them early, and the seed disk itself
is FAT. So on QEMU, `vm start` writes `lib/modules/RELEASE` into the guest's
root before boot whenever the kernel changes:

1. It finds the root partition named by `--root-device` (`/dev/vdaN`) in
   the disk's GPT and checks that it holds ext2, ext3 or ext4.
2. It runs `e2fsck -p` on the partition, which replays the journal a panic
   leaves behind and preens. If that isn't enough, the start fails;
   `vm start NAME --repair` runs `e2fsck -fy` first, which can remove
   damaged files.
3. It indexes the tree with the host's `depmod`, out-of-tree modules
   included, and replaces the guest's tree for that release with
   `debugfs`, writing `.vmlab-manifest` last.
4. It checks the result with `e2fsck -fn`.

An unchanged kernel is skipped. `vm logs NAME` shows what happened under
`fsck`. The host needs e2fsprogs (`host doctor` reports `linux-modules`).
Otherwise, and for other roots, the seed script below installs the modules
at boot, so a kernel whose release isn't already on the template may not
boot. A FreeBSD host has no `depmod`: there a kernel without `modules.dep`
is left to the seed, and so is indexing out-of-tree modules.

On bhyve the guest boots its installed kernel first, installs the new one
with its modules and reboots, so it needs none of this.

## What the seed does at every boot

cloud-init applies the hostname and a static address matched by MAC. Its
`bootcmd` then runs `vmlab/linux-guest.sh` from the seed disk, before sshd
starts. Everything it writes is flushed to disk before it finishes, so a
panic or hard reset soon after boot can't leave the guest broken. It:

1. installs root's authorized key and the sshd drop-in
   (`/etc/ssh/sshd_config.d/50-vmlab.conf`), and creates the SSH host keys
   once per VM, or again if one is empty. cloud-init would write these only
   on the first boot, without flushing them;
2. for kdump, formats the dump disk (`/dev/disk/by-id/virtio-vmlab-dump`)
   as ext4 the first time, mounts it at `/var/crash` and points
   kdump-tools or kexec-tools there;
3. writes or removes the proxy settings for apt, dnf and SSH sessions,
   following `guest_proxy`;
4. installs `lib/modules/RELEASE` from the payload disk (label `VMLABPAYLD`)
   and runs `depmod`, when the payload's `MANIFEST` differs from the one
   recorded in `/lib/modules/RELEASE/.vmlab-manifest`. On QEMU vmlabd has
   normally written the tree already (see [Modules](#modules));
5. on bhyve, if it is not already running the delivered kernel (by release,
   or by the manifest recorded in `/var/lib/vmlab/kernel-manifest` when a
   rebuild keeps the release):
   - installs it as `/boot/vmlinuz-RELEASE`;
   - builds an initrd with update-initramfs or dracut when none is
     delivered;
   - makes it the boot loader's default;
   - writes the reboot marker to the dump disk, unmounting `/var/crash`
     first, since kernels built without `CONFIG_BLK_DEV_WRITE_MOUNTED`
     refuse writes to a mounted device, and reboots once. If the marker
     can't be written it says so on the console and stays on the running
     kernel, because an unmarked reboot would end the VM.

   bhyve cannot boot a kernel directly, and an unmarked reboot ends the VM.

The dump disk is created as ext4 without a journal, so a FreeBSD host can
mount it with ext2fs even after an unclean stop. kdump-tools writes
makedumpfile's flattened format; collection keeps that file and adds a
reassembled `dump.STAMP.kdump` that crash reads.

## Crash capture

| Host | Default | Alternative |
|------|---------|-------------|
| QEMU | `guest-memory`: pvpanic pauses the panicked guest. `run collect` saves its memory as a kdump file with QMP and then stops it | `kdump` |
| bhyve | `kdump`: the capture kernel writes `/var/crash/STAMP/dump.STAMP` to the dump disk. `run collect` copies it after the VM stops | — |

`run analyze` runs `crash` with the kernel's `vmlinux` and modules.
