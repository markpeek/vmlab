# FreeBSD templates

vmlab prepares FreeBSD guests in one of two ways.

- **Mount** (UFS-root templates on a FreeBSD host, the default there). The
  controller mounts the template's GPT/UFS root and writes `rc.conf`,
  `sshd_config`, `/root/.ssh/authorized_keys` and `/boot/kernel` (the kernel
  and `.ko` files; `.debug` files only for VMs created with
  `--guest-debug`) directly. Any amd64 UEFI GPT/UFS image works; nothing
  needs to be installed in the guest.
- **Seed** (every FreeBSD guest on a Linux host, ZFS-root templates on any
  host, and `vm create --provisioning seed`). The host doesn't write the
  guest's root, so it attaches two FAT disks. The seed disk (label `CIDATA`) holds
  the rc.conf block, sshd settings and public key. The payload disk (label
  `VMLABPAYLD`) holds `boot/kernel/kernel`, the kernel's `.ko` files and a
  `MANIFEST`. The template must contain the `vmlab` rc.d hook from this
  directory.

## Making a seed-ready template

To build the template from source, use the bricoler recipe in the user guide
(section 6). Its overlay installs this hook. For an existing image, do this
once, on any FreeBSD system or in the guest:

```sh
install -m 0555 vmlab /etc/rc.d/vmlab   # from share/vmlab/guest/freebsd
sysrc vmlab_enable=YES
sysrc savecore_enable=NO   # vmlab collects dumps from the host
```

Then export the disk as a raw GPT image and import it with
`vmlab template import NAME IMAGE`.

At every boot, the hook:

1. writes the managed block to `/etc/rc.conf.local`, which sets the hostname,
   `ifconfig_vtnet0`, `sshd_enable` and `dumpdev="/dev/vtbd1"`;
2. installs root's authorized key and sshd settings, which carry the proxy
   variables when `guest_proxy` is set;
3. when `guest_proxy` is set, writes `/usr/local/etc/pkg/repos/vmlab-proxy.conf`
   so pkg reaches its repositories through the proxy without SRV lookups,
   and removes it when `guest_proxy` is unset. Templates with a hook from
   before this step still get the proxy variables, but pkg can't use the
   proxy until the hook is reinstalled;
4. prints `vmlab: seed applied` on the console, which `vm wait` looks for
   when the guest never becomes reachable;
5. if the payload's `MANIFEST` differs from `/boot/kernel/.vmlab-manifest`,
   copies the kernel and modules into `/boot/kernel` and reboots once. The
   supervisor allows exactly this reboot. Every later reboot, such as the one
   after a panic dump, ends the VM. When the payload has no `zfs.ko`, the
   kernel has ZFS built in or none, so the hook removes the template's
   `zfs.ko`, which wouldn't match the new kernel.

A ZFS-root template works the same way; the kernel must have ZFS, as
`zfs.ko` or built in. The seed and payload disks are `vtbd2` and `vtbd3`.

The dump disk is always the second virtio disk (`vtbd1`). On a Linux host,
vmlab reads FreeBSD kernel dumps from it with a built-in savecore-compatible
reader. kgdb analysis needs a FreeBSD `kgdb` binary configured as `kgdb` in
`vmlab.toml`. Without one, `run analyze` leaves the collected `vmcore.N`,
`info.N` and kernel manifest in place for offline analysis.
