# vmlab User Guide

## 1. Scope

This guide installs and operates `vmlab` for disposable FreeBSD and Linux
kernel and device-driver testing, on a FreeBSD host with bhyve or a Linux host
with QEMU and KVM. It covers the default local, host-only configuration. Where
the hosts differ, the steps are given for each; the lab commands are the same.

Commands that modify the host require administrator access. Day-to-day lab
commands run as a trusted member of the `vmlab` group.

## 2. Host prerequisites

On either host you need:

- An amd64 host with hardware virtualization enabled.
- Free space on a local filesystem (file storage), or a ZFS pool.
- Go 1.27.3 to build this repository.
- The analyzer for each guest OS you will debug: `kgdb` suitable for the
  FreeBSD guest kernel, or `crash` for Linux guests. A host without one can
  still collect dumps for offline analysis.
- Optionally `swtpm` (FreeBSD package `swtpm`, Debian `swtpm`), only for VMs
  with a TPM (section 12.1).

A FreeBSD host additionally needs:

- bhyve and the vmm, nmdm, bridge, and tuntap kernel facilities.
- UEFI firmware for bhyve, such as the `edk2-bhyve` package.
- A C compiler, FreeBSD headers, and libvmmapi for the build.

A Linux host additionally needs:

- KVM (`/dev/kvm`) and `/dev/net/tun`.
- QEMU 7.2 or later (`qemu-system-x86_64`, for example Debian's
  `qemu-system-x86`).
- OVMF UEFI firmware (Debian's `ovmf`, providing
  `/usr/share/OVMF/OVMF_CODE_4M.fd` and `OVMF_VARS_4M.fd`).
- iproute2 and util-linux (`losetup`, `findmnt`, `mount`).
- e2fsprogs and kmod (`depmod`), installed on Debian by default, to write
  Linux guests' modules into their root before boot. Without them the guest
  installs its modules at boot, and a kernel with a new release may not boot.
- `zfsutils-linux` only for ZFS storage.

Guest images are raw amd64 UEFI disks: FreeBSD with GPT and a UFS root
filesystem, or a Linux cloud-init image. See section 6 for template
requirements.

## 3. Install the host

Both hosts take the same steps: create the `vmlab` group, build and install,
configure, and start the service.

`make install` installs:

- the binaries;
- `/usr/local/etc/vmlab.toml`, only if it doesn't exist yet, and always
  `/usr/local/etc/vmlab.toml.example`;
- the guest template hooks under `/usr/local/share/vmlab/guest`;
- the agent skill under `/usr/local/share/vmlab/skills/vmlab`;
- the service for the host OS.

Every installed file belongs to root, because vmlabd runs the helpers as
root. Run it with `sudo`; an unprivileged `make install` refuses, unless
`DESTDIR` is set to stage a package.

On FreeBSD, rc.d supervises vmlabd through `daemon(8)`, which restarts it
five seconds after it exits on its own. Section 3.3 covers upgrades.

For each user whose AI agent operates labs, link the skill into the agent's
skills directory, running as that user, not root:

```sh
make install-skill SKILLS_DIR=$HOME/.claude/skills     # or ~/.codex/skills
```

It links `SKILLS_DIR/vmlab` to the installed skill, so each upgrade updates
it. An agent on another machine needs its own copy of `skills/vmlab`.

Group membership is fixed when the login session starts. After adding
yourself to `vmlab`, log out completely and log in again. Another shell in
the same session is not enough. Check with `id -Gn`.

vmlab creates its host-only bridge and tap interfaces itself. You don't need
`cloned_interfaces`, a static bridge or tap, forwarding or NAT in
`/etc/rc.conf`. You don't need bridge configuration in systemd-networkd,
NetworkManager or `/etc/network/interfaces` either. The one exception is the
guest package proxy, which needs the bridge at boot (section 12.2). Keep
network managers from claiming the lab bridge and `tap*` interfaces.

Enabling the service starts the controller. VMs are still started
explicitly.

### 3.1 FreeBSD host

**1. Create the group and add yourself.** If the group already exists, omit
`groupadd`. Then log out, log in again, and check `id -Gn`.

```text
sudo pw groupadd vmlab
sudo pw groupmod vmlab -m USER
```

**2. Build and install.** From the repository root:

```text
make
sudo make install
sudo install -d -o root -g vmlab -m 2770 /var/tmp/vmlab-imports
```

This installs the rc script `/usr/local/etc/rc.d/vmlabd`.
`/var/tmp/vmlab-imports` is where you put images to import. The
set-group-ID bit makes staged files inherit the `vmlab` group.

**3. Load the kernel facilities.**

```text
sudo sysrc kld_list+="vmm nmdm if_bridge"
sudo kldload -n vmm nmdm if_bridge
```

FreeBSD GENERIC includes tuntap. For a custom kernel that provides it only as
a module, add the modern module name:

```text
sudo sysrc kld_list+="if_tuntap"
```

Do not add the obsolete `if_tap` name.

**4. Configure.** Create the SSH key and edit `/usr/local/etc/vmlab.toml`
(section 4).

**5. Start the service and initialize storage.**

```text
sudo sysrc vmlabd_enable=YES
sudo service vmlabd start
vmlab host init --confirm
```

After later configuration changes, run `sudo service vmlabd restart`.

### 3.2 Linux host

**1. Create the group and add yourself.** If the group already exists, omit
`groupadd`. Then log out, log in again, and check `id -Gn`.

```text
sudo groupadd vmlab
sudo usermod -aG vmlab USER
```

**2. Build and install.** From the repository root:

```text
make
sudo make install
sudo install -d -o root -g vmlab -m 2770 /var/tmp/vmlab-imports
```

This installs the systemd unit
`/usr/local/lib/systemd/system/vmlabd.service`. `/var/tmp/vmlab-imports` is
where you put images to import. The set-group-ID bit makes staged files
inherit the `vmlab` group.

**3. Configure.** Create the SSH key and edit `/usr/local/etc/vmlab.toml`
(section 4). Most Linux hosts have no ZFS pool, so set
`storage_backend = "file"` (section 4.2).

**4. Start the service and initialize storage.**

```text
sudo systemctl daemon-reload
sudo systemctl enable --now vmlabd
vmlab host init --confirm
```

After later configuration changes, run `sudo systemctl restart vmlabd`. The
unit stops only the daemon, so running guests and their console sockets
survive a restart. The bridge module loads when the controller creates the
lab bridge.

### 3.3 Upgrading

Install the new release over the old one and read the report before
restarting vmlabd:

```text
git pull && make
sudo make install
sudo vmlabd --check --config /usr/local/etc/vmlab.toml
sudo service vmlabd restart           # or: sudo systemctl restart vmlabd
vmlab host doctor
```

`make install` keeps your `vmlab.toml`, refreshes `vmlab.toml.example`,
and ends by running the check. Then:

1. Fix anything the check reports. It runs the new vmlabd against the
   running one's state, changing nothing, so this is the time to edit
   `vmlab.toml` or follow an upgrade step.
2. Restart vmlabd. The new vmlabd records the settings it started with.
   The next upgrade's check compares against them.

`vmlabd --check` first validates the configuration as the new release reads
it. It names unknown settings with their lines, and gives the replacement
for a removed one. It exits with status 1 when the configuration is
invalid. The report that follows never changes the exit status:

| Check | Reports |
|---|---|
| `settings` | Whether a record exists of the settings vmlabd last started with. Releases before this one keep none, so the first upgrade from one can't list changed defaults. The `vm:` rows still show their effect. On a first install, the only row, saying there is nothing to upgrade. |
| `setting:NAME` | A setting whose value changes at the restart. For a changed default, it gives the line that keeps the old value. A setting new in this release that `vmlab.toml` already sets is named with its value. |
| `new-settings` | Settings new in this release, left at their defaults. `vmlab.toml.example` describes them. |
| `lab-cidr`, `data-disks` | host doctor's checks of defaults that can be wrong for this host, shown only when they warn. `lab-cidr`: `lab_cidr` overlaps a range FreeBSD's network tests or slirp use, as the `192.0.2.0/24` default of earlier releases does; an upgrade keeps that value when `vmlab.toml` sets it, so no `setting:` row names it, and section 12.5 moves it. `data-disks`: data disks, on by default, may be given more than the free space under the storage root; lower `max_data_disk_total` or set `max_data_disks = 0`. |
| `upgrade:NAME` | An upgrade step the running release hasn't had and that settings can't show: a vmlabd started by an earlier rc script, FreeBSD templates whose guest hook may need replacing, or agents' skills copied by an earlier release's `make install-skill`, to link instead. |
| `vm:NAME` | A VM whose next start moves it to another address, or that won't start, with the fix: anything `vm start` would refuse, such as a memory size without a unit, a limit it exceeds, outbound network with no recorded owner, a VM made for another hypervisor or for emulation, or sockets too long under `socket_path`. |

`host doctor` runs the `vm:` checks too, so lab users see a VM that won't
start without root.

To bring `vmlab.toml` up to the new example, with its descriptions of
every setting, merge them and review the difference:

```sh
vmlabd --merge-config --config /usr/local/etc/vmlab.toml --output /tmp/vmlab.toml.new
diff -u /usr/local/etc/vmlab.toml /tmp/vmlab.toml.new
sudo install -m 0640 /tmp/vmlab.toml.new /usr/local/etc/vmlab.toml
```

`--merge-config` prints `vmlab.toml.example` (or the file `--example`
names) with your settings in place of its lines, keeping your lines as
written. It comments out the example's lines for settings your file
doesn't set, so they follow the release's defaults, and adds settings the
example doesn't show at the end. It marks each of your lines that sets a
default: such a line keeps its value when a later release changes the
default, so comment it out unless you mean to pin the value.
`--comment-defaults` comments them all out for you. It refuses to print a
merge that would change any setting. Comments in your file are lost,
except at the ends of setting lines. It changes nothing else.

It needs only to read both files, which root and the `wheel` group (`root`
on Linux) can read; use `sudo` if you're in neither. `--output` creates a
new file only you can read, as `vmlab.toml` is closed to other users, and
refuses one that exists; `--output -`, the default, prints the merge.

Run the check as root: it reads `state_root`, which is closed to other
users. An earlier release's rc script started vmlabd in a way the current
script can't stop. `upgrade:rc-script` reports that and gives the `kill`
command to use before `service vmlabd start`.

## 4. Configure the controller

The controller reads `/usr/local/etc/vmlab.toml`. `make install` creates it
from `config/vmlab.toml.example`, whose comments describe every setting and
its default. It sets only `helper_root`; every other line is commented out
and shows the default. Uncomment a line to change it: a setting the file
sets keeps its value when a later release changes the default. Restart the
service after changing it.

These are the settings you are most likely to change:

| Setting | Default | Change it when |
|---|---|---|
| `ssh_authorized_keys` | unset | You want keys in every guest, such as a team's or an agent's (section 4.1). |
| `storage_backend` | `"zfs"` | The host has no ZFS pool: use `"file"` (section 4.2). |
| `zfs_root` | `"zroot/vmlab"` | Your pool or dataset has another name. |
| `bridge`, `lab_cidr` | `"bridge99"`, `"10.231.0.0/24"` | They clash with the host's networks (section 12.5). |
| `default_memory`, `default_cpus`, `dump_size` | `"2G"`, `2`, `"4G"` | VMs need other defaults. |
| `max_cpus`, `max_memory`, `max_running_memory` | unset (no limit) | Lab users share the host and should not take all of its CPUs or memory. `max_cpus` and `max_memory` limit each VM; `max_running_memory` limits all running VMs together. The defaults must fit within them. Memory sizes here need a unit of M, G or T. |
| `allowed_import_roots` | `["/usr/obj", "/var/tmp/vmlab-imports"]` | Templates or kernels live elsewhere. |
| `allowed_passthrough` | `[]` | VMs need PCI devices (see below). |
| `generations_retain`, `build_max_bytes` | `5`, `"4G"` | Section 7.1. |
| `guest_proxy` | unset | Guests need packages (section 12.2). |
| `allow_emulation` | unset | You run arm64 guests, or amd64 guests with `--hypervisor qemu` (section 12.3). |
| `emulated_9p` | `"mapped-xattr"` | You compare an emulated VM's 9P share with bhyve's lib9p and have a QEMU that supports `"passthrough"` (section 12.3). |

`allowed_passthrough` holds bhyve `B/S/F` selectors or, for QEMU, vfio-pci
addresses such as `0000:03:00.0`.

Paths to firmware and tools default from `hypervisor`, which itself defaults
to `bhyve` on FreeBSD and `qemu` on Linux:

| Setting | bhyve | qemu |
|---|---|---|
| `firmware` | `/usr/local/share/edk2-bhyve/BHYVE_UEFI_CODE.fd` | `/usr/share/OVMF/OVMF_CODE_4M.fd` |
| `firmware_vars` | not allowed | `/usr/share/OVMF/OVMF_VARS_4M.fd`, copied per VM |
| `qemu_binary` | not allowed | `/usr/bin/qemu-system-x86_64` |
| `kgdb` | `/usr/local/bin/kgdb` | `/usr/local/bin/kgdb` |
| `crash` | `/usr/bin/crash` | `/usr/bin/crash` |

`qemu_binary` must be `/usr/bin/qemu-system-x86_64`,
`/usr/local/bin/qemu-system-x86_64` or `/usr/libexec/qemu-kvm`.

`swtpm` defaults to `/usr/local/bin/swtpm` on FreeBSD and `/usr/bin/swtpm` on
Linux. It must be one of those two paths.

### 4.1 SSH keys

A guest's root `authorized_keys` holds the keys from two places:

- **The user who created the VM.** `vm create` and `run start` send that
  user's public key (section 9.1). Each lab user brings their own key.
- **The host.** `ssh_authorized_keys` in `vmlab.toml` names a file of keys
  for every guest, such as a team's or an automation account's.

vmlab owns root's `authorized_keys` in the guest. Every start rewrites it with
the current keys, so a key removed from the host file is revoked when the VM
next starts. If no key is left, the file is emptied.

`vm create` fails when neither gives a key, since nothing could log in over
SSH. `--no-ssh-key` creates the VM anyway, for console-only work or a
template with its own keys. While no key reaches such a VM, vmlab leaves its
`authorized_keys` as the template has it. Once the host file has keys, they
replace the template's.

Each user creates a dedicated key rather than reusing a personal login key:

```text
ssh-keygen -t ed25519 -f ~/.ssh/vmlab -N ''
```

For host keys, write them one per line, as in an `authorized_keys` file:

```toml
ssh_authorized_keys = "/usr/local/etc/vmlab-authorized-keys"
```

Blank lines and `#` comments are allowed. Each key must be a plain
`TYPE KEY [COMMENT]` line: `authorized_keys` options such as `command=` or
`from=` are refused, in the file and from clients. The file is read at each
start, so a change reaches a guest when it next starts.

Private keys stay with the client and never pass through the daemon. The
daemon never reads a user's files either: the client reads the user's
public key and sends the key itself, which the daemon validates.

### 4.2 Storage on an existing filesystem

To use the host's existing UFS, ext4 or xfs disk instead of ZFS, set:

```toml
storage_backend = "file"
storage_root = "/var/db/vmlab/storage"
```

`storage_root` defaults to `state_root/storage`. The file backend ignores
`zfs_root`.

No ZFS pool is needed. Each VM gets a full copy of its template and its own
dump image, so creation takes time and disk space. Creation checks free space
first. Collection needs room for one more dump copy, plus the extracted
artifacts. Neither backend grows the guest filesystem when an imported disk is
padded to a larger size.

Rules: storage paths are absolute, contain no whitespace (and no commas in
`storage_root`), and are not inside a 9P share.

ZFS stays the default. Switching backends does not migrate existing VMs. Use
new state and storage roots and import the templates again. `host init
--confirm` initializes the selected backend. `host doctor` checks it, and
doesn't require ZFS for file storage.

## 5. Verify the host

Run the human-readable readiness report:

```text
vmlab host doctor
```

For automation:

```text
vmlab --json host doctor
```

Every check must pass before starting a run. On FreeBSD, `host doctor`
recognizes kernel facilities that are either built in or dynamically loaded.
On Linux it checks `/dev/kvm`, `/dev/net/tun`, the QEMU version, the OVMF
variable template, and that each allowlisted passthrough device is bound to
vfio-pci. It reports, without changing, `ip_forward` and
`bridge-nf-call-iptables`: keep the lab subnet unrouted, and note that
firewall rules apply to bridged lab traffic when the latter is 1. Missing
analyzers are listed but do not fail the host.

The JSON report also has a `capabilities` block:

```json
{"hypervisor": "qemu", "host_os": "linux", "storage": "file",
 "guest_os": ["freebsd", "linux"],
 "dump_methods": ["dump-disk", "guest-memory", "kdump"],
 "analyzers": ["crash"], "gdb_stub": true}
```

If the client reports `Permission denied`, confirm:

- the user logged out and back in after joining `vmlab`;
- `id -Gn` includes `vmlab`;
- the service is running;
- `/var/run/vmlab/control.sock` belongs to the configured group.

## 6. Prepare a template

### FreeBSD templates

vmlab prepares a FreeBSD guest in one of two ways before each start:

- **Mount**, on a FreeBSD host: the controller mounts the template's UFS
  root and writes the configuration and kernel into it. Any amd64 UEFI
  GPT/UFS image works.
- **Seed**: the controller attaches two small FAT disks, one with the
  configuration and one with the kernel, and the `vmlab` rc.d hook in the
  guest applies them at boot. When the kernel changed, the hook installs it
  and the guest reboots once. The image must contain the hook from
  `/usr/local/share/vmlab/guest/freebsd` (see its README). The host never
  mounts the guest's root, and on ZFS storage its disk has `volmode=dev`,
  so the host doesn't even read its partition table.

`template import` reads the image's partition table and records its root
file system (`template list` shows it under ROOT). Seed is used for
ZFS-root templates, which the host can't mount, and for every FreeBSD
guest on a Linux host; mount for UFS templates on a FreeBSD host.
`vm create --provisioning seed` chooses seed for a UFS template too.
Templates imported before vmlab recorded the root file system show `-` and
use mount; import a ZFS image again to use it.

A ZFS-root VM's kernel must have ZFS: `zfs.ko` among its files, or
`options ZFS` built in. `vm create` refuses a kernel with neither, since
the guest couldn't mount its root.


Place a raw image below an allowed import root. For example:

```text
sudo install -o root -g vmlab -m 0640 \
  FreeBSD-15.1-STABLE-amd64-ufs.raw \
  /var/tmp/vmlab-imports/FreeBSD-15.1-STABLE-amd64-ufs.raw
```

Verify upstream checksums and compression before importing. Import the image:

```text
vmlab template import freebsd-15-ufs \
  /var/tmp/vmlab-imports/FreeBSD-15.1-STABLE-amd64-ufs.raw
```

List registered templates:

```text
vmlab template list
```

Remove a template only when no required runs depend on it:

```text
vmlab template remove freebsd-15-ufs --confirm
```

### FreeBSD templates from source

To test a kernel against a matching world, build the template from your
source tree. The recommended way is bricoler (`pkg install bricoler`), whose
`freebsd-vm-image` task builds world and kernel with `-DNO_ROOT` and makes a
GPT/UFS image with makefs and mkimg, without root. Its images have what vmlab
needs: a `freebsd-ufs` root labeled `rootfs`, an ESP, and a serial console.

Make an overlay once. It adds the `vmlab` hook, which seed provisioning needs
on a Linux host and for a ZFS root on any host (a UFS root on bhyve doesn't
use it), and leaves crash dumps to vmlab:

```text
mkdir -p ~/vmlab-overlay/etc/rc.d ~/vmlab-overlay/etc/rc.conf.d
install -m 0555 /usr/local/share/vmlab/guest/freebsd/vmlab ~/vmlab-overlay/etc/rc.d/vmlab
echo 'vmlab_enable="YES"' > ~/vmlab-overlay/etc/rc.conf.d/vmlab
echo 'savecore_enable="NO"' > ~/vmlab-overlay/etc/rc.conf.d/savecore
```

Build the image and import it:

```text
bricoler --workdir ~/bricoler-work freebsd-vm-image \
    --freebsd-src-git-checkout/url=/usr/src \
    --freebsd-vm-image/overlay=$HOME/vmlab-overlay \
    --freebsd-vm-image/swap_size=1G
install -m 0640 ~/bricoler-work/freebsd-vm-image/image.amd64.amd64.img \
    /var/tmp/vmlab-imports/src-amd64.raw
vmlab template import src-amd64 /var/tmp/vmlab-imports/src-amd64.raw
```

- **The first build is a full buildworld and buildkernel**, about 45 minutes
  on 16 CPUs. bricoler uses its own object directory and ignores `src.conf`
  and `make.conf`. Install ccache to speed up later builds. To make a new
  image from the same build, for example with a different overlay, add
  `--skip`: bricoler then reuses the build and only remakes the image.
- **`url=/usr/src`** uses your tree as it is; bricoler doesn't fetch or
  check out anything in it. Without it, bricoler clones FreeBSD's main branch.
- **vmlab replaces what bricoler configures for its own VMs.** Each start
  writes the hostname, a static address, root's `authorized_keys` and the
  sshd policy over bricoler's DHCP setting and generated key. Other image
  options are `--freebsd-vm-image/image_size` (GiB, default 10) and
  `--freebsd-vm-image/hostname`.
- **Boot it with a kernel from the same source.** Your own build in
  `/usr/obj` (section 7.1) is the usual choice. bricoler's object directory
  isn't an import root.
- **Templates are immutable.** A userland change needs a new image and a new
  template name, such as `src-amd64-20261130`. Kernel changes don't: use
  `vm build`.

Other ways to build an image also work:

- `make -C /usr/src/release ... NO_ROOT=1 vm-image` (section 12.4);
- an image you made yourself.

Install the hook and turn off `savecore` in either kind, as in
`/usr/local/share/vmlab/guest/freebsd/README.md`. vmlab only needs a GPT disk
that boots on the hypervisor, with a UFS root or, with the hook, a ZFS root.

**A ZFS root.** Add `--freebsd-vm-image/filesystem=zfs` to the bricoler
command (with `--skip` to reuse an earlier build). Its pool is named
`zroot`. The overlay above provides the hook, which ZFS roots need on every
host:

```text
bricoler --workdir ~/bricoler-work freebsd-vm-image --skip \
    --freebsd-src-git-checkout/url=/usr/src \
    --freebsd-vm-image/overlay=$HOME/vmlab-overlay \
    --freebsd-vm-image/filesystem=zfs
install -m 0640 ~/bricoler-work/freebsd-vm-image/image.amd64.amd64.img \
    /var/tmp/vmlab-imports/src-amd64-zfs.raw
vmlab template import src-amd64-zfs /var/tmp/vmlab-imports/src-amd64-zfs.raw
```

A seed-provisioned FreeBSD guest's disks are: `vtbd0` root, `vtbd1` dump,
`vtbd2` seed, `vtbd3` payload, then any data disks. If `vm wait --ssh` times
out and the serial log has no `vmlab: seed applied` line, the template
probably lacks the hook; `vm wait` says so.

### Linux templates

Use a distribution "generic cloud" image with cloud-init's NoCloud data
source and `openssh-server`, converted to raw. Record the root filesystem
as the kernel's `root=` argument:

```text
vmlab template import debian-13 \
  /var/tmp/vmlab-imports/debian-13-generic-amd64.raw \
  --guest-os linux --root-device /dev/vda1
```

Install `kdump-tools` or `kexec-tools` in the image beforehand when using the
`kdump` dump method; lab guests have no Internet access. Guests on bhyve
need GRUB with `grub-set-default` (Debian/Ubuntu) or `grubby` (Fedora) to
boot a delivered kernel. See `/usr/local/share/vmlab/guest/linux/README.md`.

## 7. Kernels

A **kernel** is what a guest boots and is debugged with: the kernel, its
modules and their debug files, each recorded with its SHA-256. A VM either
boots a **named kernel** or follows a **build**, a kernel build tree from
which `vm build` takes numbered **generations**. Each collected run keeps the
kernel its dump came from, so analysis always uses the crashed kernel.

Kernel files live once each in a content store, `state_root/store`, keyed by
hash, so kernels share unchanged files. A file is deleted when no kernel,
generation or collected run lists it.

### 7.1 Iterating on your own kernel

Point a VM at your build tree, here a FreeBSD build under an allowed root
such as `/usr/obj`:

```text
vmlab vm create dev --template freebsd-15-ufs \
  --build /usr/obj/usr/src/amd64.amd64/sys/GENERIC --disposable
vmlab vm start dev && vmlab vm wait dev --ssh
```

`vm create --build` takes generation 1 at once. Then, for every change:

```text
make -C /usr/src buildkernel KERNCONF=GENERIC -DKERNFAST
vmlab vm build dev          # generation 2: only changed files are stored
vmlab vm stop dev && vmlab vm start dev && vmlab vm wait dev --ssh
```

- **Only `vm build` reads the tree.** `vm start` boots the VM's current
  generation, so a start is predictable even while a build runs. `vm build`
  works while the VM runs; the new generation boots at the next start. It
  says when nothing changed.
- **A half-finished build is refused.** FreeBSD kernels and modules record a
  checksum of their debug file, and Linux `bzImage` files their release;
  `vm build` checks them.
- **Going back:** `vm start dev --generation 1` boots an earlier generation
  and makes it current. `vm generations dev` lists them with what changed,
  which one is current and booted, and the runs that use them.
- **Keeping one:** `vm generation pin dev 1 dev-good` makes it a named
  kernel, sharing its files.
- **Retention:** each VM keeps its newest `generations_retain` generations
  (default 5) plus its current and last-booted ones; collected runs keep
  their own. `build_max_bytes` (default 4G) limits one kernel. Both are
  `vmlab.toml` settings, and `host doctor` reports the store's size.
- `vm set-kernel dev --kernel NAME` or `--build DIR` switches a stopped VM
  without changing its disk.

### 7.2 Out-of-tree modules

Add `--modules DIR`, once per directory, to `vm create --build`,
`vm set-kernel` or `kernel register`, for modules built outside the kernel
tree, such as a driver under development:

```text
vmlab vm create dev --template freebsd-15-ufs --disposable \
  --build /usr/obj/usr/src/amd64.amd64/sys/GENERIC --modules /usr/obj/ebpf
```

- They are part of every generation, and checked like the kernel's own.
- FreeBSD guests get them in `/boot/modules`, Linux guests in
  `/lib/modules/RELEASE/extra`; a module the build no longer has is removed
  at the next start. Loading them is the test's job (`kldload`, `modprobe`).
- A module with the name of one in the kernel's tree is refused: the guest
  would load only one of them.
- `run analyze` loads their debug information automatically. `--module`
  still adds a module that isn't part of the kernel.

### 7.3 Named kernels

Register kernels that aren't your build tree, such as a distribution kernel
or a baseline several VMs share:

```text
vmlab kernel register generic-15 /usr/obj/usr/src/amd64.amd64/sys/GENERIC
vmlab vm create base-1 --template freebsd-15-ufs --kernel generic-15
```

`--kind build` (the default) reads a build tree; `--kind bundle` a directory
of files at its top level. A FreeBSD source must contain `kernel`,
`kernel.debug`, and the `.ko`/`.ko.debug` pairs to include.

Register a Linux kernel build tree after installing its modules into it:

```text
make -j"$(nproc)" bzImage modules
make modules_install INSTALL_MOD_PATH="$PWD"
vmlab kernel register linux-dev "$PWD" --guest-os linux
```

The tree needs `arch/x86/boot/bzImage` and `vmlinux` with debug info;
`System.map`, `.config` and `lib/modules/RELEASE` are copied when present.
A Linux `--kind bundle` holds `bzImage` (or `vmlinuz`) and `vmlinux` at its
top level, with optional `System.map`, `config`, `initrd`, `release` and
`lib/modules`. For QEMU direct boot without an initrd, build the root disk's
drivers into the kernel (`CONFIG_VIRTIO_BLK=y`, `CONFIG_EXT4_FS=y`) and
include `CONFIG_PVPANIC=y` and `CONFIG_PVPANIC_MMIO=y`.

`kernel list` shows each named kernel's size, the space only it uses, and
the VMs and runs that use it. `kernel remove NAME` deletes one that no VM
uses, and that no VM booted without being collected since: that VM's crash
dump would need the kernel to be analyzed.

A VM's template and kernel must have the same guest OS and architecture.
Keep the manifest hash from JSON output with test results: it identifies the
kernel a dump is analyzed with.

## 8. Create and operate a VM

For a reusable lifecycle managed explicitly:

```text
vmlab vm create test-1 \
  --template freebsd-15-ufs \
  --kernel generic-15 \
  --disposable
vmlab vm start test-1
vmlab vm status test-1
vmlab --json vm stats test-1
```

`vm create` takes these flags (`run start` takes most of them too):

| Flag | Purpose | Notes |
|---|---|---|
| `--template NAME` | Template to copy | |
| `--kernel NAME` | Named kernel to boot | Use `--kernel` or `--build`, not both. |
| `--build DIR` | Kernel build tree to follow | Takes generation 1 at once (section 7.1). `--kind` and `--modules` apply only with `--build`. |
| `--disposable` | Allow `vm destroy` without `--confirm` | Does not schedule automatic cleanup. |
| `--memory`, `--cpus` | Guest memory and vCPU count | Default to `default_memory` and `default_cpus`. Memory needs a unit of M, G or T (`2048M`, `2G`): the hypervisors read a bare number as megabytes. Must fit `max_memory` and `max_cpus`, and on bhyve the host's `hw.vmm.maxcpu`. |
| `--dump-method` | `dump-disk`, `guest-memory` or `kdump` | Fixed at creation; see the table below. |
| `--gdb-port PORT` | Loopback GDB stub | |
| `--share-9p` | Private disposable 9P share | Created under `state_root/shares/NAME`. |
| `--passthrough SEL` | PCI device for the VM | Must be in `allowed_passthrough`. Repeatable. |
| `--kernel-args ARGS` | Extra Linux kernel arguments | Linux only. Space-separated words of letters, digits and `_.,:=/+@-`, such as `"oops=panic nokaslr"`. |
| `--guest-debug` | Also install the `.debug` files in the guest | FreeBSD only; see below. |
| `--tpm swtpm` or `none` | TPM 2.0 for the guest | Defaults to the template's choice (section 12.1). |
| `--disk SIZE` | Blank data disk, such as `50G` | Repeatable; see "Data disks" below. |
| `--provisioning mount` or `seed` | How a FreeBSD guest is prepared | Defaults to seed for ZFS-root templates and on Linux hosts, else mount (section 6). |

`vm set NAME --cpus N --memory SIZE` changes a stopped VM's vCPUs or memory
for its next start; give either or both. If the administrator lowers a limit,
`vm start` refuses a VM over it, and `vm set` brings the VM within.
`vm start` also refuses a VM whose memory, added to that of the running VMs,
would exceed `max_running_memory`. `host doctor` reports the defaults and
limits in `capabilities.limits`.

**Data disks.** `--disk SIZE`, repeated, gives `vm create` or `run start`
blank disks for the guest to use, such as for the ZFS test suite or GEOM
tests. Sizes are whole MiB, such as `512M` or `50G`. The disks are fixed
when the VM is created, keep their contents across stops and starts, and are
destroyed with the VM; `run collect` never copies them, and the host never
reads them.

The guest finds them by serial, which stays the same whatever other disks
the VM has:

| Guest | Disk N |
|---|---|
| FreeBSD | The disk whose ident is `vmlab-dataN` (`diskinfo -s vtbd2` prints it); also `/dev/diskid/DISK-vmlab-dataN` when `kern.geom.label.disk_ident.enable=1`, which FreeBSD release images turn off in `loader.conf` |
| Linux | `/dev/disk/by-id/virtio-vmlab-dataN` |

On FreeBSD, this finds disk 0's device:

```sh
for d in $(sysctl -n kern.disks); do
    if [ "$(diskinfo -s $d)" = vmlab-data0 ]; then echo $d; fi
done
```

They follow the system disk, the dump disk and any seed and payload disks
in the guest's disk order, so on a FreeBSD guest they are `vtbd2` onward
with mount provisioning and `vtbd4` onward with seed. For example, to run the ZFS test suite on three disks:

```text
vmlab vm create zfs-1 --template T --kernel K --disposable \
    --disk 8G --disk 8G --disk 8G
vmlab vm start zfs-1 && vmlab vm wait zfs-1 --ssh
vmlab vm ssh zfs-1 -- 'kyua -v test_suites.FreeBSD.disks="vtbd2 vtbd3 vtbd4" \
    test -k /usr/tests/sys/cddl/zfs/Kyuafile'
```

The disks are sparse: they take pool or file-system space only as the guest
writes, up to their size. The administrator caps them with
`max_data_disks` per VM (at most 5), `max_data_disk_size` per disk, and
`max_data_disk_total` for the declared size of every VM's data disks
together. The defaults are 4, `64G` and `256G`; `max_data_disks = 0`
disables data disks. `host doctor` warns when that total is more than the
free space under the storage root, since guests filling their disks would
fill it.

FreeBSD guests receive the kernel's `kernel` and `.ko` files. Its
`.debug` files (about 600 MB for a GENERIC build) stay on the host, where
`run analyze` and the loopback GDB stub use them. DDB and DTrace in the guest
use the symbol table and CTF built into the kernel. Add `--guest-debug` only to
run a debugger inside the guest against the live kernel, such as
`kgdb /boot/kernel/kernel /dev/mem`. The guest disk then needs room for the
debug files.

The dump method is fixed when the VM is created:

| Guest | bhyve | QEMU |
|---|---|---|
| FreeBSD | `dump-disk` | `dump-disk` |
| Linux | `kdump` | `guest-memory` (default) or `kdump` |

A VM is tied to the hypervisor it was created for; `vm start` refuses it on
a host running the other one.

`vm list` shows every VM with its phase, hypervisor process ID, address,
guest OS, hypervisor, template and kernel. Each phase is checked against
the running process, as `vm status` does; `--json` returns the full records.
A VM whose record can't be loaded, for example after its passthrough device
was removed from `allowed_passthrough`, is shown as `unloadable`, with the
reason below the table.

`vm stats` reads cumulative, per-vCPU counters for an owned, running VM:
kernel counters through libvmmapi on bhyve, or KVM statistics through QMP
`query-stats` on QEMU. Each counter includes its index, description, and
value. Take snapshots before and after a workload and subtract values with
matching vCPU IDs and indices to isolate that workload's activity.

### 8.1 What persists through the lifecycle

| Action | What happens to the VM's files |
| --- | --- |
| `vm create` | Creates a writable template copy (file backend) or ZFS clone and a separate dump disk. With `--share-9p`, also creates a private host directory under `state_root/shares/NAME`. The template and registered kernel remain separate. |
| `vm start` | Prepares the guest (below), then launches the hypervisor. |
| Guest shutdown, reboot, or `vm stop` | Ends the running VM. The system disk, dump disk, seed disks, UEFI variables, and 9P share remain for the next start. `vm status` also records a VM that exited on its own as stopped, with its `exit_reason`. |
| `vm destroy` | Requires a stopped VM. Removes its owned file-storage directory or ZFS dataset, including system and dump disks; its seed disks and UEFI variable store; its TPM state; its runtime logs and metadata; and, if enabled, recursively removes the private 9P share **and all its contents**. The template, registered kernel, and collected runs remain (`run remove` deletes runs). |

**On every start** vmlab overwrites the kernel and modules in the guest and
rewrites its network, SSH and dump settings. Everything else on the guest
disk persists, as do the UEFI variables, TPM state and 9P share contents.

- FreeBSD on bhyve: the host runs `fsck_ffs -p` on the stopped guest's UFS
  root, mounts it and copies the files in.
- Other pairings: vmlab writes seed and payload disks under
  `state_root/seeds/NAME`, which the guest applies at boot. A FreeBSD guest
  copies the kernel and modules from them; a Linux guest installs
  `lib/modules/RELEASE`.
- Linux on QEMU with an ext2/3/4 root: when the kernel changed, the host
  checks the root with `e2fsck -p` and writes `lib/modules/RELEASE` into it
  before boot, so the modules are there before init starts.
- The first start creates the UEFI variable store
  `state_root/nvram/NAME.fd` from `firmware_vars` (i386 guests, booted by
  bhyveload, have none). Boot entries the guest's firmware or boot loader
  write persist across starts. That first boot may reset once to use the
  entries it wrote; Ubuntu's shim does when the VM has a TPM. The first
  start of a Linux VM with a TPM on bhyve continues after one such reset;
  other starts and other VMs, including Linux on QEMU, which boots its
  kernel directly without shim, end on any unmarked reboot as usual. VMs
  created before bhyve kept variables get their store at their next
  start.

Without `--guest-debug`, a start removes `.debug` files that earlier releases
left in the guest's `/boot/kernel`.

`vm start` installs the VM's current kernel: a named kernel, or the latest
generation taken by `vm build`. It never reads the live build tree.

| Guest | Replaced at every start | Left alone |
|---|---|---|
| FreeBSD | Files with the kernel's names in `/boot/kernel`. Out-of-tree modules in `/boot/modules`; ones it delivered earlier that the kernel no longer has are removed. | Other files in `/boot/modules`. |
| Linux | The whole `/lib/modules/RELEASE` tree, when the kernel changed. | Other releases' trees. |

So a file you copy by hand over one of the kernel's files is replaced at the
next start. Put experiments under another name in `/boot/modules`, or take a
new generation. `vm start` does not reset the rest of the guest disk to the
template.

Linux on bhyve and FreeBSD on QEMU reboot once to install a new kernel; the
serial log shows two boots.

A non-disposable VM needs `vm destroy NAME --confirm`.
Destroy a VM only after pulling any files needed from its guest disk or 9P
share and saving any runtime logs needed for analysis. `run clean NAME` has
the same destruction behavior for a disposable VM created with `run start`.

### 8.2 Stop and remove a VM

For an orderly shutdown, request it inside the guest, then check `vm status`
until it reports `stopped`:

```text
vmlab vm ssh test-1 -- shutdown -p now
vmlab vm status test-1
```

`vm stop` asks for an ACPI poweroff: SIGTERM to the bhyve supervisor, which
forwards it to bhyve as a power-button press, or QMP `system_powerdown` on
QEMU. It waits up to 10 seconds (30 for an emulated VM) and reports
`VM stopped`. A VM that isn't running is left alone and the command still
succeeds, reporting `VM was not running`, so `vm stop a b c` doesn't fail on
a VM already down. Likewise `vm start` on a running VM reports `VM was
already running` and succeeds, unless it asks for `--generation` or
`--repair`, which need a stopped VM. Request a shutdown inside the guest when preserving guest
data matters:

```text
vmlab vm stop test-1
```

If the guest is hung and the test requires forced poweroff:

```text
vmlab vm stop test-1 --force
```

On QEMU, forcing a stop of a panicked `guest-memory` VM discards its memory;
collect first.

`vm reset NAME` hard-resets a running VM: `bhyvectl --force-reset`, or QMP
`system_reset` on QEMU. Like a guest reboot, it ends the VM.

`vm status` reports `exit_reason` after the VM stops, with the raw
`exit_status`:

| `exit_reason` | Meaning |
|---|---|
| `poweroff` | The guest powered off, for example after `vm stop`. |
| `reboot` | The guest rebooted, including after a panic, or `vm reset` was used. A reboot ends the VM on both hypervisors. |
| `halt` | The guest halted (bhyve). |
| `crash` | bhyve stopped the guest after a triple fault. |
| `panic` | QEMU's pvpanic device reported a guest panic. |
| `forced` | QEMU was told to quit, for example by `vm stop --force`. |
| `signal` | The hypervisor was killed by a signal. |
| `suspend` | The guest suspended (bhyve). |
| `tpm-exited` | The VM's swtpm didn't start, or ended first (section 12.1). |
| `error` | Any other exit; see `exit_status`. |

Destroy a stopped disposable VM:

```text
vmlab vm destroy test-1
```

## 9. Use the hybrid access channels

### 9.1 SSH for normal work

Set your key once in `~/.config/vmlab/client.toml` (or under
`XDG_CONFIG_HOME`):

```toml
identity = "~/.ssh/vmlab"
```

The client takes the private key from `-i`, then `VMLAB_IDENTITY`, then
`identity`. Without one, ssh uses its own default keys.

`vm create` and `run start` send a public key from `--public-key`, then
`VMLAB_PUBLIC_KEY`, then `public_key` in `client.toml`, then the identity's
`.pub` file, so setting `identity` usually covers both. Set `public_key`
only when the public key lives elsewhere:

```toml
identity = "~/.ssh/vmlab"
public_key = "~/keys/vmlab.pub"
```

When the client finds no public key, it warns that the guest gets only the
host's keys. `vm status --json` shows the key a VM was created with as
`public_key`.

Wait until the guest accepts commands, then run one:

```text
vmlab vm wait test-1 --ssh
vmlab vm ssh test-1 -- uname -a
```

`vm wait NAME` returns once the VM is running. A VM that is created but not
yet started is waited for. With `--ssh`, it waits until the guest also runs a
command on the expected kernel, so a guest still rebooting into its new kernel
does not count. The kernel is checked by the release the kernel records, when
it records one. `vm wait` fails early if the VM stops or panics, or if the
guest refuses the key for a minute. Otherwise it fails after `--timeout`
seconds (default 300). It reports the last error.

`vm ssh`, `vm push`, `vm pull` and `vm wait` accept `--connect-timeout SECONDS`
and `--ssh-option KEY=VALUE` with `ConnectTimeout`, `ConnectionAttempts`,
`LogLevel`, `ServerAliveCountMax` or `ServerAliveInterval`.

Copy a module into the guest:

```text
vmlab vm push test-1 ./if_example.ko /tmp/if_example.ko
```

On a Linux guest, load a pushed module with `insmod` over `vm ssh`.

Copy results back:

```text
vmlab vm pull test-1 /tmp/test-results.txt ./test-results.txt \
  -i /home/USER/.ssh/vmlab
```

Use `-r` with `push` or `pull` for directories.

These helpers disable persistent host-key storage because disposable VMs can
reuse private lab addresses with new host keys. Do not use them for non-lab
systems. They also use bounded connection and server-alive timeouts so an SSH
process terminates after a guest panic instead of waiting indefinitely.

### 9.2 Serial for panic capture and recovery

Read bounded serial, broker, and hypervisor logs:

```text
vmlab vm logs test-1 --lines 200
```

`serial.log` moves to `serial.log.1` when it reaches 16 MiB, replacing the
previous one, so a VM keeps its last 16 to 32 MiB of serial output. `vm logs`
reads across both, from the last 4 MiB of each log, and `run collect` copies
those ends into the run.

Attach interactively only when boot recovery or DDB input is needed:

```text
vmlab vm console test-1
```

Press Ctrl-] to detach. Do not open `/dev/nmdm*`, QEMU serial sockets or
QMP sockets directly. The broker must remain the only serial reader so bytes
are captured exactly once. A Linux guest's kernel console is `ttyS0`.

## 10. Run a controlled panic test

This section uses a FreeBSD guest; section 10.1 gives the Linux differences.
Create and start a disposable run in one operation:

```text
vmlab run start panic-1 \
  --template freebsd-15-ufs \
  --kernel generic-15
```

Confirm the dump device and debugger policy over SSH:

```text
vmlab vm ssh panic-1 -- \
  /sbin/dumpon -l
vmlab vm ssh panic-1 -- \
  /sbin/sysctl debug.debugger_on_panic
```

The expected dump device is `vtbd1`. Attach the serial console in another
terminal if interactive observation is required:

```text
vmlab vm console panic-1
```

Trigger the controlled panic through SSH:

```text
vmlab vm ssh panic-1 -- \
  /sbin/sysctl debug.kdb.panic=1
```

The SSH session will normally disconnect. Serial should show
`panic: kdb_sysctl_panic`, a backtrace, dump progress, and `Dump complete`.
Depending on guest kernel policy, it may enter DDB or automatically reboot.

If DDB appears, use its `dump` command to write the configured dump and
`reset` or `reboot` only after the dump completes.

### 10.1 Linux guests

Start the run with a Linux template and kernel:

```text
vmlab run start panic-2 \
  --template debian-13 \
  --kernel linux-dev
```

An oops is not a panic unless the guest runs with `oops=panic` (through
`--kernel-args`) or `panic_on_oops=1`. Trigger a controlled crash with:

```text
vmlab vm ssh panic-2 -- \
  /bin/sh -c "'echo 1 > /proc/sys/kernel/sysrq; echo c > /proc/sysrq-trigger'"
```

Serial shows `Kernel panic`. What happens next depends on the dump method:

- `guest-memory` (QEMU): pvpanic pauses the guest. The VM stays `running`
  with `guest_state: "guest-panicked"`, and can still be inspected through
  an already configured `--gdb-port`. Without a pvpanic driver in the guest,
  `panic=10` reboots it and the VM stops; pass `--kernel-args panic=0` to
  keep such a guest running for collection instead.
- `kdump`: the capture kernel saves a vmcore to `/var/crash` on the dump
  disk and reboots, which stops the VM.

## 11. Collect, reboot, and analyze

For `dump-disk` and `kdump`, check status until the VM is stopped. For
`guest-memory`, collect while the panicked VM is still running; collection
saves its memory and then stops it.

```text
vmlab run status panic-1
```

Collect before restarting or reusing the dump device:

```text
vmlab run collect panic-1
```

The command returns an artifact directory. Its `collection.json` records:

| Field | Meaning |
|---|---|
| `method` | The dump method used. |
| `savecore_ok` | The core was extracted, by savecore or the method's equivalent. |
| `verified` | The extracted core passed its check. |
| `clear_ok` | The dump disk is ready for the next panic. |
| `dump_snapshot` or `dump_copy` | For `dump-disk` and `kdump`: the ZFS snapshot or file-backend `raw/dump.raw` copy of the dump disk, taken before extraction and kept. |

Confirm that `savecore_ok`, `verified` and `clear_ok` are all `true`.

- `dump-disk`: the controller extracts `vmcore.N` and `info.N` with savecore
  on FreeBSD hosts or a built-in savecore-compatible reader on Linux hosts,
  and verifies them before clearing the dump header.
- `kdump`: it mounts the dump disk's ext4 filesystem read-only and copies the
  newest `/var/crash` directory written since the VM started into `kdump/`.
- `guest-memory`: it writes `vmcore.kdump` over QMP and verifies its header.

Restart the VM and verify it is reachable:

```text
vmlab vm start panic-1
vmlab vm ssh panic-1 -- uname -a
```

Analyze the preserved core:

```text
vmlab run analyze panic-1
```

It analyzes the VM's newest collected run. Runs are named by VM and time,
so a VM created with the name of a destroyed one never picks up that VM's
runs: only runs collected after it was created count.

For a separately built driver, pass its loadable module. A sibling
`MODULE.ko.debug` file is required:

```text
vmlab run analyze panic-1 \
  --module /var/tmp/vmlab-imports/BUILD_SHA/MODULE.ko
```

The pair must be below an allowed import root. It is hashed and copied into
the run artifact.

Linux guests are analyzed with `crash` and the kernel's `vmlinux`, which
writes `crash.txt` (`sys`, `bt`, `log`, `ps`, `bt -a`). It loads the kernel's
`lib/modules` unless `--module` files are given. For Linux a sibling
`.ko.debug` is optional, because modules can carry their own debug info.

`analysis.json` records the `analyzer` and whether the report is
`conclusive`. kgdb loads the guest's modules from the run's kernel, not
from the host's `/boot`, and `kernel_modules` lists the ones it read. A
module the run's kernel doesn't have, such as one the template installed,
can be found only on the host, under the path the guest loaded it from.
kgdb then reads the host's build, so the analysis names that file in
`foreign_symbols` and is inconclusive; pass the guest's copy with
`--module` instead. If the analyzer is not installed on this host, `run analyze`
fails with a message naming the run directory, which is ready for offline
analysis with the recorded kernel.

To analyze a run on another host, copy its kernel files into it first:

```text
vmlab run export panic-1
```

This copies the latest run's kernel files into the run directory under
`kernel/`.

Review `kgdb.txt` or `crash.txt` in the returned artifact directory. Triage in
this order:

1. Panic string.
2. Current or faulting thread.
3. First useful frame above panic and trap machinery.
4. Driver-owned frames.
5. Other interrupt, taskqueue, teardown, or lock-related threads.
6. Symbol warnings or corrupt frames that make the result inconclusive.

`run clean` destroys a disposable run's VM. Its collected runs stay:

```text
vmlab run clean panic-1
```

It refuses a VM made with plain `vm create`, which takes
`vm destroy NAME --confirm`.

**Collected runs** stay in `artifact_root` until you remove them; `vm destroy`
and `run clean` never delete them. `run list` shows each with its VM,
collection time, size (the disk space its files use, after compression, as
`du` counts it, so what removing it frees), whether it holds a dump, the
analysis result and its state: `current` (the VM still exists), `replaced` (a newer VM took the name
and never analyzes it) or `orphaned` (the VM is gone).

```text
vmlab run list
vmlab run list --orphaned
```

`run remove` deletes runs by name, or in bulk with filters that must all
match: `--vm NAME`, `--orphaned` (destroyed or replaced VMs), `--older-than`
(`30d`, `12h`), or `--all`. It also destroys the run's dump snapshot while
the VM exists, and frees kernel-store files no other kernel, generation or
run keeps. Without `--confirm` it lists what it would remove; in a terminal
it then asks once (anything but `y`, or Ctrl-C, removes nothing), and
elsewhere, as in scripts, it exits with status 2. With `--json` it prints
only the refusal, with `needs_confirm: true`; `run list` with the same
filters shows what would go. `--all` can't be combined with filters:

```text
vmlab run remove --orphaned
vmlab run remove t-z-1796151556 --confirm
vmlab run remove --older-than 30d --confirm
```

A removed run can't be recovered: it holds the crash dump and the exact
kernel files that crashed. Only directories vmlab collected are touched;
other files in `artifact_root` are left alone. `host doctor` reports the
number of runs, their size and how many are leftovers.

### 11.1 Repeatable sample-driver loop

The repository's `examples/device-driver` directory contains `panic_open`, a
root-only character device that panics on its first open. Normal deployment
builds, uploads, and loads the new driver, then returns without triggering or
waiting for a panic:

```text
examples/device-driver/run-example.sh deploy
```

Run the watcher in another terminal while normal tests execute:

```text
examples/device-driver/run-example.sh watch
```

If serial capture reports a panic, the watcher notifies the user and prints
the safe next action. With automatic dumps, wait for `Dump complete` and a
stopped VM, then run:

```text
examples/device-driver/run-example.sh recover
```

For interactive investigation, deploy with `--ddb`, attach with `vm console`,
and run `dump` before rebooting. A new VM can instead be created with
`--gdb-port PORT` for bhyve's limited loopback live-GDB interface. Recovery is
never automatic in the normal workflow because it would remove the chance to
inspect the live panic state.

The explicit `demo` command retains the old deploy-open-panic-recover loop and
prompts immediately before the intentional crash. See the example README for
commands, defaults, and evidence-retention behavior. `examples/linux-driver`
shows the same loop for a Linux guest with an out-of-tree module.

### 11.2 Unattended test runs

`run test` runs a command in a VM to the end, without holding an SSH session
open, and brings back what it left:

```text
vmlab run start reg-1 --template bricoler-regress --kernel k --cpus 8 --memory 8G
vmlab run test reg-1 --timeout 2h \
  --result /root/kyua-report.txt --result /root/kyua.db \
  -- /usr/tests/run-kyua -j 8 sys/netpfil
```

It starts the VM if it is stopped and waits for SSH. Then it starts the
command detached in the guest, as root in root's home directory, with its
output in `/var/tmp/vmlab-test/ID/`, and watches the test and the VM. The
command is shell text, as `vm ssh` passes it. Tests run without the proxy
variables, which would send their own connections through the proxy; pass
`--keep-proxy` to keep them. The guest's console shows
`vmlab: test ID started` and `vmlab: test ID ended with status N`.

The results go into a new local directory (`--output`, by default
`NAME-test-YYYYmmdd-HHMMSS`):

| File | Contents |
|---|---|
| `output.log` | the command's output |
| `status` | its exit status |
| `results/` | each `--result` file or directory |
| `serial.log` | the end of the serial log |
| `summary.json` | VM, kernel, network, command, outcome, exit status, duration, collected run, warnings, problems |

| Outcome | Exit status | VM afterwards |
|---|---|---|
| `passed`: the command exited 0 | 0 | running |
| `failed`: it exited with another status | 1 | running |
| a vmlab error, or a pass whose results couldn't all be saved | 2 | as it was |
| `panicked` | 3 | stopped, collected; or still running, left for you |
| `rebooted`: the guest rebooted during the test, with no panic on its console | 3 | stopped (a reboot ends the VM); not collected |
| `stopped`: the VM powered off, halted or was stopped during the test, with no panic on its console | 3 | stopped; not collected |
| `timeout`: still running after `--timeout` (default 1h), or no SSH answer | 4 | running |

On a panic, a VM that stops once its dump is written is collected (`run
collect`, and `run analyze` with `--analyze`; `--no-collect` skips it). A
panicked VM that keeps running is left as it is, for `vm console` (DDB) or
GDB: a guest-memory VM paused by pvpanic (`run collect` saves its memory),
or a guest whose console shows a panic but that hasn't stopped two minutes
later. For a kdump guest, `run test` first waits up to a minute for the
crash kernel to load, and warns if it doesn't: a panic before then leaves
no dump. `run test` never destroys the VM.

A reboot the test caused, such as `shutdown -r`, stops the VM like any
reboot. When the serial log shows the test's start line and no panic after
it, the outcome is `rebooted`, nothing is collected, and the output so far
stays in the guest under `/var/tmp/vmlab-test/ID/` until the VM starts
again. A power-off or halt, including `shutdown -p` or a `vm stop` from
outside, is `stopped` the same way. A reboot or power-off after a panic,
or a reboot whose console doesn't show the start line, is reported as
`panicked` and collected. A panic here is FreeBSD's `panic:`, or Linux's
`Kernel panic`, `Oops:`, `BUG:` or `general protection fault`: an oops on
a kdump guest goes straight to the crash kernel without a `Kernel panic`
line.

A command's exit status isn't always the test result: bricoler's `run-kyua`
exits 0 when tests fail. Pull the report (`kyua-report.txt`, `kyua.db`) and
read it. Ctrl-C stops watching; the test keeps running in the guest.

## 12. Advanced

These features are optional. Each needs extra host setup.

### 12.1 A TPM for the guest

`vm create NAME --tpm swtpm` (or `run start --tpm swtpm`) gives the VM a TPM
2.0 backed by `swtpm`, a software TPM. A template can make it the default
with `template import ... --tpm swtpm`; `--tpm none` then declines it for one
VM. The choice is stored with the VM.

| | bhyve | QEMU |
|---|---|---|
| Guest device | TPM 2.0 CRB on the LPC bridge, with an ACPI `TPM2` table (`-l tpm,swtpm,SOCKET`) | `tpm-crb`, through swtpm's control channel |
| Firmware | `edk2-bhyve` includes the TCG2 measured-boot drivers | OVMF built with TPM 2 support (Debian's is) |

How it behaves:

- **Identity persists.** The TPM's state (endorsement key, NV indexes, owner
  hierarchy) is in `state_root/tpm/NAME`, mode 0700, kept across starts,
  stops and guest reboots and removed by `vm destroy`. Every VM starts with
  an empty state of its own: templates never carry one, so two VMs never
  share an endorsement key.
- **PCRs reset at every boot.** `vmlab-supervise` starts a new swtpm before
  each hypervisor run and stops it, saving its state, when the hypervisor
  exits. A guest reboot ends the VM on both hypervisors, so each boot sees a
  freshly reset TPM, as after a platform reset. A provisioning reboot gets a
  new swtpm too.
- **A failed TPM is reported.** If swtpm doesn't start, `vm start` fails with
  its log and `exit_reason` is `tpm-exited`. If it ends while the guest runs,
  bhyve exits at the guest's next TPM command. `vm status` then reports
  `exit_reason: "tpm-exited"`, and, while the hypervisor still runs,
  `tpm_device.exited: true`.
- **Crash capture is unaffected.** swtpm keeps running while the guest sits
  in DDB, under GDB or paused after a panic.

`vm status` reports the TPM as `tpm_device`: its state directory, socket,
log and swtpm PID. `vm logs` includes the swtpm log as `tpm`, and
`run collect` copies it into the artifacts as `swtpm.log`. The state itself
is not collected: it holds the VM's keys.

To return a stopped VM's TPM to its manufactured state, for example to test
first-boot provisioning, run:

```text
vmlab vm tpm reset NAME [--confirm]
```

A non-disposable VM needs `--confirm`. The next start creates a new
endorsement key and empty NV storage.

`host doctor` reports swtpm's version. Its check fails only when swtpm is
missing and a VM or template asks for a TPM; such a VM refuses to start
rather than start without its TPM. vmlab never passes the host's own TPM
(`/dev/tpm0`) to a guest.

In the guest, FreeBSD needs `device tpm` in the kernel, which amd64 `GENERIC`
has on 15, or `tpm_load="YES"` in `/boot/loader.conf`, for `/dev/tpm0`;
`security/tpm2-tools` reads it.
Linux kernels with `CONFIG_TCG_CRB` find it as `/dev/tpm0` and
`/dev/tpmrm0`.

### 12.2 Guest package access

Guests have no route off the lab network and no DNS. To let them install
packages, run squid on the host, listening only on the bridge address, and
set `guest_proxy`. squid accepts requests only from `lab_cidr`, forwards only
to the domains in an allowlist, and caches package downloads. vmlab never
installs, starts or changes squid, the firewall or rc.conf; it only tells
guests where the proxy is and checks it from `host doctor`.

**1. Create the bridge at boot.** Without a proxy, vmlab creates the bridge
when the first VM starts and gives it the first address of `lab_cidr`
(section 3). squid can't listen on an address that doesn't exist yet, so
create the bridge at boot with that address. vmlab reuses a bridge that
exists.

```sh
# FreeBSD
sysrc cloned_interfaces+=bridge99
sysrc ifconfig_bridge99="inet 10.231.0.1/24 up"
service netif cloneup bridge99   # or reboot
```

On Linux, define the bridge with that address in systemd-networkd or netplan.

**2. Install and configure squid.** `vmlabd --print-squid-config` prints a
configuration that matches `bridge`, `lab_cidr` and `guest_proxy` (port 3128
when unset). It reads its allowlist from
`/usr/local/etc/vmlab-squid-domains.txt`, which `make install` creates with
the Debian and Ubuntu archives, `apt.llvm.org` and `pkg.freebsd.org`; other
common sites are listed commented out. `make install` doesn't replace an
existing list; compare it with `vmlab-squid-domains.txt.example`.

```sh
# FreeBSD
pkg install squid
vmlabd --print-squid-config > /usr/local/etc/squid/squid.conf
squid -k parse            # check the configuration
squid -z                  # create the cache directories
sysrc squid_enable=YES
service squid start

# Linux (Debian)
apt install squid
vmlabd --print-squid-config > /etc/squid/squid.conf
squid -k parse && systemctl restart squid
```

Regenerate the configuration after changing `lab_cidr` or `guest_proxy`.
After editing the allowlist, run `squid -k reconfigure`.

**3. Point vmlab at it.** In `vmlab.toml`:

```toml
guest_proxy = "http://10.231.0.1:3128"
```

It must be `http://` with the bridge address and a port. Restart vmlabd and
run `host doctor`: its `guest-proxy` check fetches `guest_proxy_probe`
(default `http://deb.debian.org/debian/`) through the proxy. A refusal shows
squid's HTTP status; denied requests also appear in squid's `access.log`.

**4. Start VMs again.** Guest settings are written at every start and removed
when `guest_proxy` is unset:

| Guest | Settings |
|---|---|
| All | sshd `SetEnv` with `http_proxy`, `https_proxy`, `no_proxy` (and upper-case forms), so every `vm ssh` session has them. Console logins don't. |
| Linux | `/etc/apt/apt.conf.d/90vmlab-proxy`; a `proxy=` line in `/etc/dnf/dnf.conf` when it exists; `/etc/ssh/sshd_config.d/51-vmlab-proxy.conf` |
| FreeBSD | the managed block in `/etc/ssh/sshd_config`; `/usr/local/etc/pkg/repos/vmlab-proxy.conf`, which points each repository that uses SRV mirror lookup (`pkg+https://`, which needs DNS) at the same URL over plain `https://` with `mirror_type: "none"`, keeping its branch |

FreeBSD templates used with seed provisioning need the current `vmlab` rc.d
hook for the pkg override; see
`guest/freebsd/README.md`.

Then, for example:

```text
vmlab vm ssh test-1 -- apt-get update
vmlab vm ssh test-1 -- apt-get install -y kdump-tools
vmlab vm ssh fbsd-1 -- pkg install -y gdb
```

**Caching.** squid caches plain-HTTP downloads. HTTPS is tunnelled, so it is
filtered by host name but not cached. Debian cloud images fetch over
`https://`; `guest_proxy_apt_http = true` switches `deb.debian.org` and
`security.debian.org` to `http://` in Linux guests so packages are cached.
apt still checks the archive signatures. The switch isn't undone when the
setting is turned off. pkg fetches over HTTPS and is not cached.

### 12.3 Emulated guests: arm64, and amd64 with `--hypervisor qemu` (experimental)

FreeBSD/arm64 guests can run on an amd64 host under QEMU's software emulation,
beside ordinary bhyve VMs. Install QEMU (FreeBSD package `qemu-nox11`), set
`allow_emulation = true`, and read "Emulated guests" in `SECURITY.md` first:
run only trusted kernels.

```text
vmlab template import arm64-15 /approved/FreeBSD-arm64-aarch64-ufs.raw --arch arm64
make -C /usr/src buildkernel TARGET=arm64 TARGET_ARCH=aarch64 KERNCONF=GENERIC
vmlab kernel register arm64-generic /usr/obj/usr/src/arm64.aarch64/sys/GENERIC
vmlab vm create arm-1 --template arm64-15 --kernel arm64-generic --cpus 2 --disposable
```

- `kernel register` reads the architecture from the kernel. A template and
  kernel must match. The template's `--arch` is taken as given.
- vmlab chooses how a VM runs: hardware virtualization for the host's own
  architecture, emulation for others. `vm list` shows `qemu (emulated)`, and
  `host doctor` lists `architectures`.
- Emulated VMs have no passthrough, TPM or `vm stats`. A 9P share is served
  by QEMU's 9P server rather than bhyve's. Crash dumps, `run analyze`, the
  GDB stub, SSH and package access work as for amd64.
- Boot takes about a minute. A guest that is still booting may not react to
  `vm stop`; check `vm status` before using `--force`. Other vmlab commands
  wait while `vm stop` does.
- Timing, memory-ordering and hardware-driver results from an emulated guest
  are not evidence about real arm64 hardware.

Building only `kernel` and its modules is enough: each `vm start` installs the
kernel and modules in the guest. Copy or register the cross-built
`sys/GENERIC` directory from an approved import root.

To build the arm64 image from source instead, run bricoler's recipe (section
6) with `--freebsd-src-build/machine=arm64/aarch64`, and import the image with
`--arch arm64`. Its image is `image.arm64.aarch64.img`. The arm64 loader
uses the EFI console in place of bricoler's `console=comconsole`, and serial
output still reaches `vm logs`.

**amd64 under emulation.** `vm create --hypervisor qemu` and
`run start --hypervisor qemu` run an amd64 guest under QEMU on a FreeBSD host, beside bhyve, from the same
templates and kernels. The main use is comparing QEMU's devices with bhyve's:
for example, running a guest's 9P client against QEMU's 9P server as well as
bhyve's (lib9p) shows which side a 9P problem is on.

```text
vmlab vm create p9-bhyve --template freebsd-15 --kernel generic --share-9p --disposable
vmlab vm create p9-qemu --template freebsd-15 --kernel generic --share-9p --hypervisor qemu --disposable
```

- With `allow_emulation` set, `host doctor` shows
  `amd64 (bhyve hardware, qemu emulated)` and checks the emulator and
  firmware, which come with the `qemu-nox11` package.
- The guest gets QEMU's q35 machine, with virtio disks and network like
  bhyve's, so the same images boot. A VM keeps its hypervisor: it can't
  move between bhyve and QEMU later. `--hypervisor bhyve` names the
  default explicitly; on a Linux host `--hypervisor qemu` is the native
  KVM engine, not emulation.
- QEMU emulates every instruction, so guests are much slower than under
  bhyve: a stock 15.1 image took 30 to 70 seconds to reach the login prompt
  on a 16-thread host, depending on load. Timing results don't carry over.
- By default (`emulated_9p = "mapped-xattr"`), QEMU keeps the ownership
  and modes of files a guest creates in the share as `user.virtfs.*`
  extended attributes, not on the host files as bhyve's lib9p does, so
  `state_root`, which holds the shares, must be on a file system that
  supports them, such as ZFS. When comparing the two servers, expect two
  differences from QEMU's side: on a FreeBSD host a group change is lost,
  and a symlink is stored as a regular file holding its target.
- `emulated_9p = "passthrough"` applies owners and modes to the host
  files, as lib9p does, so the two servers can be compared without those
  differences. Stock QEMU on FreeBSD sets a new file's mode through
  `/proc/self/fd`, which FreeBSD lacks, so every create in the share
  fails; it needs a QEMU built with the fix, which uses
  `fchmodat(AT_EMPTY_PATH)`. With passthrough set, `host doctor`'s
  `emulation:9p` check fails a QEMU without it. The setting applies at
  each emulated VM's next start; recreate VMs whose shares already hold
  files, since files written under one model don't read correctly under
  the other.
- `run test` gives an emulated VM four times as long as a bhyve one to
  answer SSH and, after a panic, to write its dump. Set `--timeout` for the
  test itself, which also runs slower.

### 12.4 i386 guests

FreeBSD/i386 guests run under bhyve on a FreeBSD amd64 host, with hardware
virtualization. FreeBSD 15 ships no i386 images, so build the image and
kernel from source. i386 kernels are scheduled to leave stable/15 after the
last 14.x release (September 2027).

**1. Build world and kernel.** This takes about 45 minutes on 16 CPUs:

```text
make -C /usr/src -j$(sysctl -n hw.ncpu) TARGET=i386 TARGET_ARCH=i386 buildworld buildkernel
```

**2. Make the image.** This needs no root:

```text
make -C /usr/src/release TARGET=i386 TARGET_ARCH=i386 WITH_VMIMAGES=1 \
    VMFORMATS=raw VMFSLIST=ufs NO_ROOT=1 NOPKGBASE=1 WITHOUT_QEMU=1 vm-image
```

`NOPKGBASE` installs the system you built instead of pkgbase packages. The
image is `/usr/obj/usr/src/i386.i386/release/vm.ufs.raw`.

bricoler's recipe (section 6) with `--freebsd-src-build/machine=i386/i386`
also works. It does steps 1 and 2 and makes an image with `gptboot` and no
ESP; bhyveload ignores `gptboot` and reads the UFS root. Its image is
`image.i386.i386.img`; import it with `--arch i386`. Step 3 still applies.

**3. Turn off split-lock traps.** stable/15 makes every new host process,
bhyve included, take an alignment fault on a locked access that crosses a
cache line, and the guest inherits it. i386 kernels make such accesses, so
the guest panics with `Fatal trap 14: alignment fault` while booting.
`vm start` refuses i386 VMs until you run:

```text
sudo sysctl hw.splitlock_force=0
```

Add `hw.splitlock_force=0` to `/etc/sysctl.conf` to keep it.

**4. Create the VM.**

```text
vmlab template import freebsd-15-i386 /var/tmp/vmlab-imports/vm.ufs.raw --arch i386
vmlab vm create x86 --template freebsd-15-i386 --disposable \
    --build /usr/obj/usr/src/i386.i386/sys/GENERIC
```

Builds, generations, crash collection and `run analyze` work as for amd64.

- bhyve's UEFI firmware is 64-bit, and an i386 kernel can't boot from UEFI.
  Instead, before each run the supervisor starts `bhyveload`, which runs the
  guest's own loader from its disk. Loader output appears on the console.
  `vm stop` while the loader waits, such as at its boot menu, ends it and
  records a poweroff; bhyve doesn't start.
- i386 VMs can't have a TPM or `--gdb`. bhyve's GDB stub reports amd64
  registers, which gdb can't use with an i386 kernel.
- Linux hosts can't run i386 guests yet.

### 12.5 Changing lab_cidr

Each VM's address comes from its tap number within `lab_cidr`, so a new
`lab_cidr` moves every VM: a stopped VM shows its new address in
`vm status`, and its next start saves it and configures the guest with it
(Linux guests through a new cloud-init instance). Running VMs keep their
address until they stop. Tap N gets the subnet's address 10+N, so
`lab_cidr` must be a /28 or larger; a VM whose tap has no address in a
smaller new subnet refuses to start.

Earlier versions defaulted to `192.0.2.0/24`, which FreeBSD's
network tests also configure in guests. `host doctor` warns when
`lab_cidr` overlaps a range those tests or slirp use. To move:

1. Stop the VMs, then set `lab_cidr` in `vmlab.toml`, for example to the
   default `10.231.0.0/24`.
2. Give the bridge the new gateway (the first address), where it is created
   at boot: `sysrc ifconfig_bridge99="inet 10.231.0.1/24 up"` and
   `service netif restart bridge99` on FreeBSD, or the bridge's
   systemd-networkd or netplan file on Linux. `host doctor`'s `lab-bridge`
   check shows what it has.
3. With `guest_proxy`, change it to the new gateway, regenerate squid's
   configuration (`vmlabd --print-squid-config`) and restart squid.
4. Update any pf or nftables rules that name the lab subnet.
5. Restart vmlabd, run `vmlab host doctor`, and start the VMs.

### 12.6 Outbound network

Lab guests normally reach only the host, and the proxy if it is set up.
An **outbound** VM also gets a second NIC with internet access, for tests
that fetch sources, use git or ssh, or need more than HTTP(S) packages.

**Turning it on** in `vmlab.toml`, in one of two modes:

```toml
outbound = "slirp"            # FreeBSD 15.1 or later: bhyve's user-mode NAT
# or
outbound = "bridge"           # a tap on a bridge you run, with your DHCP and NAT
outbound_bridge = "bridge1"

outbound_allow = ["user:alice", "group:vmlab-net"]   # or ["*"]; empty: root only
```

| | slirp | bridge |
|---|---|---|
| Hosts | FreeBSD/bhyve | FreeBSD and Linux |
| Guests | bhyve guests (amd64, i386) | also emulated (arm64) guests |
| Setup | none in vmlab; a pf rule recommended | a bridge, DHCP, NAT and firewall rules (below) |
| Traffic | TCP and UDP | any IP: ICMP, IPv6 if you route it |
| Firewall | by the slirp helper's user | by the guests' subnet |

Slirp needs nothing set up, which suits a workstation. Bridge mode is the
only mode on Linux hosts, since QEMU's slirp runs inside QEMU as root where
no firewall rule can single it out; it is also the way to give emulated
guests outbound access, `ping`, or faster transfers.

`outbound_allow` takes `user:NAME`, `group:NAME`, `uid:N` and `gid:N`.
Names are resolved on each request, so a user added to a listed group is
allowed once they log in again. A name that doesn't resolve allows nobody;
`host doctor` warns about it, and vmlabd still starts.
`host doctor` reports the mode and whether you may use it
(`capabilities.network`).

**Per VM:**

```text
vmlab vm create dev --template T --kernel K --network outbound
vmlab run start panic-1 --template T --kernel K --network outbound
vmlab vm set dev --network lab        # a stopped VM; outbound again later
```

`network = "outbound"` in `client.toml` makes it your default; the client
says so whenever it applies. `vm status` and `vm list` show each VM's
network, and each collected run's `vm.json` records it.

- vmlab checks you against `outbound_allow` at `vm create` and `vm set`, and
  checks the VM's **owner** at every start: a VM whose owner lost access, or
  started after the administrator set `outbound = "none"`, is refused with
  the reason rather than started without its NIC. Move it to the lab
  network with `vm set NAME --network lab`. `vm set` checks the owner too,
  so a VM created before owners were recorded can't be given outbound
  network; recreate it.
- With slirp, not for emulated (arm64) guests: their slirp would run
  inside QEMU as root, which the pf rule can't single out. Bridge mode
  serves them.

**In the guest** the outbound NIC is the second one (`vtnet1`, or the NIC
matched by its MAC `02:76:6d:01:…` on Linux) and takes DHCP, from slirp or
from your server on the bridge, which brings the default route and a
resolver; the lab NIC keeps its static address. Traffic leaves with the
host's address.

**The proxy.** Outbound VMs' SSH sessions never get the proxy variables,
which would send tests' own connections through it. Their package managers
follow `outbound_package_proxy`:

| `--network` | `guest_proxy` | `outbound_package_proxy` | Guest |
|---|---|---|---|
| lab | set | (ignored) | sessions and package managers via the proxy |
| outbound | set | `true` (default) | package managers via the proxy, everything else direct |
| outbound | set | `false` | all direct |
| either | unset | (ignored) | no proxy |

Settings are applied at each start. The proxy caches apt's plain-HTTP
fetches (`guest_proxy_apt_http`); HTTPS passes through uncached, and its
allowlist still applies to package managers.

**Host exposure with slirp.** Through slirp a guest can reach anything the host can,
including the host's own services: sshd on loopback, the lab bridge's
address (the proxy) and the host's LAN address. bhyve runs slirp in
`/usr/libexec/bhyve-slirp-helper` as user `nobody`, so pf can block that
for the helper alone. Tested on FreeBSD 15.2 with pf otherwise empty:

```text
lab_net = "10.231.0.0/24"
dns     = "192.0.2.53"        # the host's resolver, from /etc/resolv.conf
pass  out quick proto { tcp, udp } to $dns port 53 user nobody
block return out quick proto { tcp, udp } to { self, 127.0.0.0/8, $lab_net } user nobody
```

The `pass` rule keeps name resolution working when the resolver is local.
`self` is expanded when the rules load, so reload them when the host's
addresses change, and don't use `set skip on lo0`. To also keep guests off
other machines on your LAN or tailnet, add 10.0.0.0/8, 172.16.0.0/12,
192.168.0.0/16, 100.64.0.0/10 and 169.254.0.0/16 to the block list. Then
set `outbound_host_blocked = true`; `host doctor` warns until you do, and
again if pf isn't enabled. vmlab never writes firewall rules.

**Bridge mode.** Each outbound VM gets a second tap, named from its lab
tap (`tapN` pairs with `tap(N+16384)`), which vmlab creates at start, adds
to `outbound_bridge` and destroys with the VM or at `vm set --network lab`.
Everything else is yours: vmlab never creates the bridge, since without
your DHCP and NAT a guest would get nothing. `host doctor` fails while the
bridge is missing, and warns when its subnet overlaps `lab_cidr` or IPv4
forwarding is off; it can't see your DHCP or NAT.

On FreeBSD, with the uplink `igc0` and the guests on 10.232.0.0/24:

```sh
# /etc/rc.conf
cloned_interfaces="bridge1"
ifconfig_bridge1="inet 10.232.0.1/24 up"
gateway_enable="YES"           # net.inet.ip.forwarding=1
dnsmasq_enable="YES"           # pkg install dnsmasq
pf_enable="YES"
```

```text
# /usr/local/etc/dnsmasq.conf: DHCP and DNS on bridge1 only
interface=bridge1
bind-interfaces
dhcp-range=10.232.0.50,10.232.0.250,1h
```

```text
# /etc/pf.conf
ext     = "igc0"
out_net = "10.232.0.0/24"
lab_net = "10.231.0.0/24"
nat on $ext inet from $out_net to any -> ($ext)
# Keep state for the host's own connections, such as SSH to guests, so
# their replies pass the blocks below.
pass  out all
# DHCP and DNS from the host; then nothing else of the host's, nor the lab.
pass  in quick proto udp from any to any port 67
pass  in quick proto { tcp, udp } from $out_net to 10.232.0.1 port 53
block return in quick from $out_net to { self, $lab_net }
# Forwarding is on for every interface: keep lab-only guests, which can add
# a default route through the host, from using it. pf can't negate a list,
# so this is a pass and a block.
pass  in quick from $lab_net to { self, $lab_net }
block return in quick from $lab_net to any
```

Keep `pass out all`: pf keeps no state for packets no rule matches, so
without it the replies to the host's own connections fall into the blocks.
vmlabd's SSH to every VM then hangs while ping still works. Tested on
FreeBSD 15.2 with these rules alone. As with slirp, add your LAN and
tailnet ranges to the block list to leave guests only the internet, reload
the rules when the host's addresses change, and set
`outbound_host_blocked = true`.

On Linux the same parts are a bridge with an address (systemd-networkd
`.netdev` and `.network` files), dnsmasq with the same settings,
`net.ipv4.ip_forward=1`, and nftables: `masquerade` for the guests' subnet
in a `postrouting` chain; in an `input` chain `ct state
established,related accept`, then DHCP and DNS accepted, then `ip saddr
10.232.0.0/24 drop`; and in a `forward` chain `ct state
established,related accept` before the lab subnet is dropped. Without the
`ct state` rules, replies to the host's own connections and to the guests'
internet traffic are dropped.

## 13. JSON automation

Without `--json`, commands print a summary for people: one line for a change,
such as `VM started: dev (pid 4242, address 10.231.0.10, kernel generic-15)`,
and a table or one field per line for the `list`, `status`, `stats` and `logs`
commands. That text may change between releases, so scripts use `--json`.
A failed request prints `vmlab: MESSAGE` on stderr and exits with status 2;
with `--json` the failed response goes to stdout instead, with `ok: false`.

Commands that destroy what can't be recovered need `--confirm`:
`vm destroy` of a non-disposable VM, `template remove`, `vm tpm reset` of a
non-disposable VM, `host init` and `run remove`. In a terminal, a command
without it asks once instead, naming what it would destroy; anything but
`y`, or Ctrl-C, changes nothing (exit status 1, or 130 for Ctrl-C).
Elsewhere, and with `--json`, it fails as above, and the response has
`needs_confirm: true`.

`vm start`, `vm stop`, `vm reset`, `vm status`, `vm destroy`, `run status`,
`run collect`, `run clean`, `template remove` and `kernel remove` take
several names and send one request for each, in order:

```text
vmlab vm stop test-1 test-2 test-3
```

A failure is printed with its name and does not stop the rest; the command
then exits with status 2. With `--json`, each name's response is printed in
turn, which `jq` reads as a stream. `vm start --generation` takes one name.

Place `--json` before or after subcommands because it is a global option:

```text
vmlab --json run status panic-1
```

Controller responses have this shape:

```json
{
  "ok": true,
  "message": "VM status",
  "data": {}
}
```

Treat `ok: false` as a stopped workflow. Do not infer success by parsing the
human message.

`vm ssh`, `vm push`, `vm pull`, and interactive `vm console` are client-side
operations after a validated controller status lookup. They are intended for
human output rather than JSON transport of command streams.

## 14. Troubleshooting

### `make` appears to do nothing

The default target runs `go build` for all four binaries under `bin/`. Go
reuses cached build results when sources and dependencies are unchanged.
`make install` installs the binaries already in `bin/` and the service files
for the host OS; it builds only when a binary is missing, so it doesn't need
Go on root's `PATH`. Run `make` after changing the source, before
`sudo make install`.

### The daemon doesn't start or a request fails without a reason

vmlabd writes errors, such as an invalid `vmlab.toml`, to stderr. On FreeBSD
the rc script sends them to syslog as `daemon.notice` with the tag `vmlabd`,
which the default `syslog.conf` writes to `/var/log/messages`. On Linux they
are in the journal:

```text
grep vmlabd /var/log/messages
journalctl -u vmlabd
```

`vmlabd --check --config /usr/local/etc/vmlab.toml` validates the
configuration and prints the first problem, naming any unknown setting and
its line. Run as root, it also reports what restarting vmlabd changes
(section 3.3).

### A kernel module does not appear loaded

On FreeBSD, `host doctor` checks the module registry with `kldstat -v`, so
a facility may pass even when no separate `.ko` is loaded because it is built
into the kernel. For tuntap, use `if_tuntap` only on custom modular kernels.

### `/dev/kvm` or QEMU checks fail

Confirm virtualization is enabled in firmware and the `kvm_intel` or
`kvm_amd` module is loaded. `qemu-version` requires QEMU 7.2 or later. The
OVMF paths in `vmlab.toml` must match the installed firmware package.

### SSH says connection refused

The guest may still be booting, generating first-boot host keys, or running
cloud-init. Inspect:

```text
vmlab vm logs VM --lines 100
```

Retry after serial reports that sshd started. If a seed-provisioned guest
never configures its address, confirm the template has cloud-init's NoCloud
source (Linux) or the `vmlab` rc.d hook enabled (FreeBSD).

### SSH says permission denied

Check that your private key matches a key the guest has: the VM's
`public_key` in `vm status NAME --json`, or a key in the host's
`ssh_authorized_keys`. A VM keeps the public key it was created with, so
after changing your key, create the VM again. After changing the host file,
restart the VM so preparation writes the keys and key-only root SSH policy
again. Pass the matching private key with `-i` or set `identity`
(section 9.1).

### The control socket says permission denied

The socket belongs to the `socket_group` (default `vmlab`). The client
explains which case applies:

- You were added to the group after this login session began. Log in again,
  or run `newgrp vmlab` in the shell that runs `vmlab`.
- You are not in the group. An administrator adds you with
  `pw groupmod vmlab -m USER` (FreeBSD) or `usermod -aG vmlab USER` (Linux),
  and then you log in again.

### A guest clock is off by the host's UTC offset

bhyve runs guests with the RTC in UTC. A VM started by an older release used
local time; restart it once to fix the clock. Remove `/etc/wall_cmos_clock`
from FreeBSD templates. QEMU is unaffected.

### Console output is garbled or duplicated

Do not run `cu` or another reader against `/dev/nmdmNB` or a QEMU serial
socket. Stop the VM and ensure only `vmlab` owns its console. The
controller's broker configures nmdm in raw/no-echo mode and must be the
exclusive endpoint owner.

### `vm start` says the root file system is damaged

After a panic, reset or forced stop, the guest's root file system is unclean.
`vm start` checks it before changing it:

| Guest | Check | Why |
|---|---|---|
| FreeBSD on bhyve | `fsck_ffs -p`, before the host mounts the root | The host kernel would otherwise mount it read-write as it is. |
| Linux on QEMU (ext2/3/4) | `e2fsck -p`, before writing the kernel's modules | It replays the journal a panic leaves, which ext4's clean flag doesn't show. |

Both skip a clean file system and repair what an interrupted one is expected
to need.

If it needs more than that, `vm start` fails without changing the root or
starting the VM. Read the output with `vm logs NAME` (`fsck`), then either
examine the disk or repair it:

```text
vmlab vm start NAME --repair
```

`--repair` runs `fsck_ffs -y` or `e2fsck -fy`, which can remove damaged
files, so don't use it on a disk that is evidence of a file system bug. The check itself changes an
unclean disk too. `run collect` copies the last output as `fsck.log`; collect
before restarting a VM whose dump you need.

### Collection fails

Do not restart, clean, or reuse the dump device. Preserve `vm logs` output and
the reported artifact directory. Collection preserves a ZFS snapshot or a full
raw file copy before extraction. A failure while making the copy retains the
original dump and does not clear it. A `guest-memory` collection that fails
still stops the guest, so retain the partial artifact directory. Retrying
creates a separate artifact directory, including when both attempts occur in
the same second.

### The analyzer reports missing symbols or an unreadable core

Treat the analysis as inconclusive, as `"conclusive": false` in
`analysis.json` also indicates. Verify that the run's kernel manifest (and,
for Linux, `release`) belongs to the kernel the guest ran and
retain the raw artifacts.

## 15. Operational boundaries

The current release supports local amd64 UEFI FreeBSD GPT/UFS and Linux
cloud-init guests on FreeBSD/bhyve and Linux/QEMU-KVM hosts, file copies or
ZFS clones, host-only networking, SSH/SCP, brokered serial, dedicated raw dump
disks, guest-memory dumps on QEMU, and batch kgdb or crash reports.

It does not configure NAT, DHCP, remote controller access, installer ISOs,
ZFS-root guests, or an MCP transport. PCI passthrough requires both an exact
administrator allowlist entry and host boot-time `ppt` reservation (bhyve) or
vfio-pci binding (QEMU).

## 16. Protocol and verification

See the [architecture](02-architecture.md#12-go-implementation-contracts)
for protocol and record versions, and the [testing guide](testing.md) for
local checks and native acceptance prerequisites.

## Appendix A. Upgrading from symbol sets

Releases before kernels had symbol sets. The first start of a newer vmlabd
moves each into the store as a named kernel of the same name, with the same
manifest hash, points VMs at it, and removes `state_root/symbols` and
`symbol-files`. Old collected runs stay analyzable. It copies every file
once, which takes a few minutes for several GiB; the daemon accepts
requests afterwards. Scripts need `kernel register` for `symbols register`
and `--kernel` for `--symbols`.
