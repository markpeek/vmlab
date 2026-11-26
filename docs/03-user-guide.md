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
- Optionally `swtpm` (FreeBSD package `swtpm`, Debian `swtpm`; tested with
  0.10 on FreeBSD and 0.7.1 on Debian 13), only for VMs with a TPM (section 8.3).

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
- `zfsutils-linux` only for ZFS storage.

Guest images are raw amd64 UEFI disks: FreeBSD with GPT and a UFS root
filesystem, or a Linux cloud-init image. See section 6 for template
requirements.

## 3. Build and install

From the repository root, on FreeBSD:

```text
make
sudo pw groupadd vmlab
sudo pw groupmod vmlab -m USER
```

On Linux:

```text
make
sudo groupadd vmlab
sudo usermod -aG vmlab USER
```

If the group already exists, omit `groupadd`.

Log out completely and log in again after adding the user. Group membership is
fixed when the login session starts; opening another shell in the same session
is insufficient. Confirm it before continuing:

```text
id -Gn
```

Install the binaries and create the import directory:

```text
sudo make install
sudo install -d -o root -g vmlab -m 2770 \
  /var/tmp/vmlab-imports
```

`make install` installs the binaries, the configuration sample, the guest
template hooks under `/usr/local/share/vmlab/guest`, and the service: the rc
script on FreeBSD, or `/usr/local/lib/systemd/system/vmlabd.service` on Linux.
`install -d` creates the import directory if absent, assigns it to the trusted
`vmlab` group, and sets mode `2770`. The set-group-ID bit makes staged
module directories inherit that group. It does not copy an image.

On FreeBSD, load the kernel facilities and enable the service:

```text
sudo sysrc kld_list+="vmm nmdm if_bridge"
sudo sysrc vmlabd_enable=YES
```

FreeBSD GENERIC includes tuntap. For a custom kernel that provides it only as
a module, add the modern module name:

```text
sudo sysrc kld_list+="if_tuntap"
```

Do not add the obsolete `if_tap` name.

On Linux, make systemd read the new unit and enable it:

```text
sudo systemctl daemon-reload
sudo systemctl enable vmlabd
```

The unit stops only the daemon on restart, so running guests and their
console sockets survive `systemctl restart vmlabd`. The bridge module loads
when the controller creates the lab bridge.

## 4. Configure the controller

Edit `/usr/local/etc/vmlab.toml`. The installed example contains:

```toml
helper_root = "/usr/local/libexec"
socket_path = "/var/run/vmlab/control.sock"
state_root = "/var/db/vmlab"
artifact_root = "/var/db/vmlab/artifacts"
# hypervisor = "bhyve"
storage_backend = "zfs"
zfs_root = "zroot/vmlab"
bridge = "bridge99"
lab_cidr = "192.0.2.0/24"
# firmware = "/usr/share/OVMF/OVMF_CODE_4M.fd"
# firmware_vars = "/usr/share/OVMF/OVMF_VARS_4M.fd"
# qemu_binary = "/usr/bin/qemu-system-x86_64"
# kgdb = "/usr/local/bin/kgdb"
# crash = "/usr/bin/crash"
dump_size = "4G"
default_memory = "2G"
default_cpus = 2
socket_group = "vmlab"
allowed_import_roots = ["/usr/obj", "/var/tmp/vmlab-imports"]
allowed_passthrough = []
# guest_proxy = "http://192.0.2.1:3128"
dry_run = false
```

`guest_proxy` gives guests package access through a proxy on the host; see
[9.3 Guest package access](#93-guest-package-access).

The installed sample also contains explanatory comments. Settings left
unset default from `hypervisor`, which itself defaults to `bhyve` on FreeBSD
and `qemu` on Linux:

| Setting | bhyve | qemu |
|---|---|---|
| `firmware` | `/usr/local/share/edk2-bhyve/BHYVE_UEFI_CODE.fd` | `/usr/share/OVMF/OVMF_CODE_4M.fd` |
| `firmware_vars` | not allowed | `/usr/share/OVMF/OVMF_VARS_4M.fd`, copied per VM |
| `qemu_binary` | not allowed | `/usr/bin/qemu-system-x86_64` |
| `kgdb` | `/usr/local/bin/kgdb` | `/usr/local/bin/kgdb` |
| `crash` | `/usr/bin/crash` | `/usr/bin/crash` |
| `swtpm` | `/usr/local/bin/swtpm` | `/usr/bin/swtpm` |

`qemu_binary` must be `/usr/bin/qemu-system-x86_64`,
`/usr/local/bin/qemu-system-x86_64` or `/usr/libexec/qemu-kvm`. `swtpm`
must be `/usr/local/bin/swtpm` or `/usr/bin/swtpm`.
`allowed_passthrough` holds bhyve `B/S/F` selectors or, for QEMU, vfio-pci
addresses such as `0000:03:00.0`.

### Storage on an existing filesystem

To use this host's existing UFS, ext4 or xfs disk instead of ZFS, set:

```toml
storage_backend = "file"
storage_root = "/var/db/vmlab/storage"
```

No ZFS pool or additional disk is required. `storage_root` defaults to
`state_root/storage`. `zfs_root` is ignored by the file backend. Storage paths
must be absolute. Administrator-configured root aliases are resolved at startup;
symlinks below those resolved roots are rejected for image operations. The file
storage root must have no commas or whitespace, and file-backend artifact paths
must have no whitespace. Storage cannot reside inside guest-owned 9P shares.
The controller creates private directories and fully allocated raw images.
Startup repairs legacy group-writable state and also covers a configured file
storage root outside `state_root`. Clients retain access through the group-writable
control socket; directories used by privileged helpers are not group writable.
Each VM receives a full copy of its template and a separate raw dump image.
Copies take time and disk space; creation checks free space and fails cleanly
if allocation cannot finish. Collection additionally needs space for a full dump
copy plus extracted artifacts. Neither backend grows the guest filesystem when
an imported disk is padded to a larger size.

`mdconfig` (FreeBSD) or `losetup` (Linux) temporarily exposes images as
block devices for guest preparation and collection. These devices are detached
before the hypervisor opens the raw files. Interrupted preparation is recovered
using the actual backing-file mapping; a foreign mount or failed
unmount/detach blocks reuse instead of forcing it. GENERIC provides md
support; `mdconfig` can load `geom_md` when needed. No persistent
`mdconfig_*` entries in `/etc/rc.conf` or loop-device setup are required.

Keep the host module/service settings from section 3. The controller creates its
host-only bridge and tap interfaces, so no `cloned_interfaces`, static bridge/tap,
forwarding, or NAT settings are needed in `/etc/rc.conf`, and no bridge
configuration is needed in systemd-networkd, NetworkManager or
`/etc/network/interfaces`. Keep network managers from claiming the lab bridge
and `tap*` interfaces. Enabling the service starts the controller; VMs are
still started explicitly.

The default backend remains ZFS. Existing records without a backend field mean
ZFS, and changing the configured backend does not migrate them. Use separate
state and storage roots for a new backend inventory, and import templates again.
`host init --confirm` initializes the selected storage namespace; `host doctor`
checks that backend without requiring ZFS for file storage.

### 4.1 Configure hybrid SSH access

Create a dedicated key rather than reusing a personal login key:

```text
ssh-keygen -t ed25519 -f /home/USER/.ssh/vmlab -N ''
```

Add the public-key path to the daemon configuration:

```toml
ssh_authorized_key = "/home/USER/.ssh/vmlab.pub"
```

The daemon injects only this public key. The client uses the private key
directly and does not send it through the privileged controller.

Start the service and initialize the storage namespace. On FreeBSD:

```text
sudo service vmlabd start
vmlab host init --confirm
```

On Linux:

```text
sudo systemctl start vmlabd
vmlab host init --confirm
```

After later configuration changes, use `sudo service vmlabd restart` or
`sudo systemctl restart vmlabd`.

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

On a FreeBSD host, any amd64 UEFI GPT/UFS image works: the controller edits
its root directly before each start. On a Linux host, the image must contain
the `vmlab` rc.d hook from `/usr/local/share/vmlab/guest/freebsd` (see its
README); the hook applies the seed disk and installs a delivered kernel.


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
uses.

A VM's template and kernel must have the same guest OS and architecture.
Keep the manifest hash from JSON output with test results: it identifies the
kernel a dump is analyzed with.

### 7.4 Upgrading from symbol sets

Releases before kernels had symbol sets. The first start of a newer vmlabd
moves each into the store as a named kernel of the same name, with the same
manifest hash, points VMs at it, and removes `state_root/symbols` and
`symbol-files`. Old collected runs stay analyzable. It copies every file
once, which takes a few minutes for several GiB; the daemon accepts
requests afterwards. Scripts need `kernel register` for `symbols register`
and `--kernel` for `--symbols`.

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

`vm list` shows every VM with its phase, hypervisor process ID, address,
guest OS, hypervisor, template and kernel. Each phase is checked against
the running process, as `vm status` does; `--json` returns the full records.

`vm stats` reads cumulative, per-vCPU counters for an owned, running VM:
kernel counters through libvmmapi on bhyve, or KVM statistics through QMP
`query-stats` on QEMU. Each counter includes its index, description, and
value. Take snapshots before and after a workload and subtract values with
matching vCPU IDs and indices to isolate that workload's activity.

Optional create settings include `--memory`, `--cpus`, `--gdb-port`,
`--share-9p`, an administrator-allowlisted `--passthrough` selector, and
`--dump-method`. Linux guests also accept `--kernel-args`, space-separated
words of letters, digits and `_.,:=/+@-` appended to the kernel command line,
such as `"oops=panic nokaslr"`.

FreeBSD guests receive the kernel's `kernel` and `.ko` files. Its
`.debug` files (about 600 MB for a GENERIC build) stay on the host, where
`run analyze` and the loopback GDB stub use them; DDB and DTrace in the guest
use the symbols and CTF built into the kernel. Add `--guest-debug` only to run
a debugger inside the guest against the live kernel, such as
`kgdb /boot/kernel/kernel /dev/mem`; the guest disk then needs room for the
debug files.

`--tpm swtpm` gives the VM a TPM 2.0 (section 8.3).

The dump method is fixed when the VM is created:

| Guest | bhyve | QEMU |
|---|---|---|
| FreeBSD | `dump-disk` | `dump-disk` |
| Linux | `kdump` | `guest-memory` (default) or `kdump` |

A VM is tied to the hypervisor it was created for; `vm start` refuses it on
a host running the other one.

### 8.1 What persists through the lifecycle

| Action | What happens to the VM's files |
| --- | --- |
| `vm create` | Creates a writable template copy (file backend) or ZFS clone and a separate dump disk. With `--share-9p`, also creates a private host directory under `state_root/shares/NAME`. The template and registered kernel remain separate. |
| `vm start` | FreeBSD guest on a FreeBSD host: checks the stopped guest's UFS root with `fsck_ffs -p`, mounts it on the host, updates managed network, SSH, and dump settings, and copies the registered kernel's `kernel` and `.ko` files (and its `.debug` files only with `--guest-debug`) into guest `/boot/kernel` by filename. Without `--guest-debug`, `.debug` files of the kernel left there by earlier releases are removed. Every other pairing: regenerates the seed and payload disks under `state_root/seeds/NAME`, which the guest applies at boot; a FreeBSD guest copies the payload kernel and modules (and `.debug` files with `--guest-debug`) into `/boot/kernel` and a Linux guest installs `lib/modules/RELEASE`. For a Linux guest on QEMU with an ext2/3/4 root, `vm start` first checks the root with `e2fsck -p` and writes `lib/modules/RELEASE` into it with `debugfs` when the kernel changed, so the modules are there before init starts. Either way, existing files with those names are overwritten on **every start**. On QEMU, the first start also creates the UEFI variable store `state_root/nvram/NAME.fd`. It then launches the hypervisor. Other guest disk changes, UEFI variables, TPM state, and 9P share contents persist. |
| Guest shutdown, reboot, or `vm stop` | Ends the running VM. The system disk, dump disk, seed disks, UEFI variables, and 9P share remain for the next start. `vm status` also records a VM that exited on its own as stopped, with its `exit_reason`. |
| `vm destroy` | Requires a stopped VM. Removes its owned file-storage directory or ZFS dataset, including system and dump disks; its seed disks and UEFI variable store; its TPM state; its runtime logs and metadata; and, if enabled, recursively removes the private 9P share **and all its contents**. The template, registered kernel, and separately collected artifacts remain. |

`--disposable` allows `vm destroy` without `--confirm`; it does not schedule
automatic cleanup. A non-disposable VM needs `vm destroy NAME --confirm`.
Destroy a VM only after pulling any files needed from its guest disk or 9P
share and saving any runtime logs needed for analysis. `run clean NAME` has
the same destruction behavior for a disposable VM created with `run start`.

The kernel and module copies come from the stored kernel created by
`kernel register`, not from a live build directory. A kernel or module placed
only in guest `/boot/kernel` (or `/lib/modules/RELEASE`) under a filename
present in that set will be replaced at the next `vm start`. To make such a
change persistent, register the desired build as a new kernel and create
a VM with it, or install an experimental module under a separate path such as
`/boot/modules` and load it explicitly. `vm start` does not reset the entire
guest disk to the template.

How the kernel boots depends on the pairing. A Linux guest on QEMU boots the
kernel's `bzImage` directly with `root=DEVICE ro console=ttyS0,115200
panic=10` plus any `--kernel-args`. A Linux guest on bhyve, and a
FreeBSD guest on QEMU, install the delivered kernel and reboot once when it
differs from the running one. The serial log shows two boots and `vm status`
stays `running`.

### 8.2 Stop and remove a VM

For an orderly shutdown, request it inside the guest, then check `vm status`
until it reports `stopped`:

```text
vmlab vm ssh test-1 -- shutdown -p now
vmlab vm status test-1
```

`vm stop` asks for an ACPI poweroff: SIGTERM to the bhyve supervisor, which
forwards it to bhyve as a power-button press, or QMP `system_powerdown` on
QEMU. It waits up to 10 seconds (30 for an emulated VM). Request a shutdown inside the guest when
preserving guest data matters:

```text
vmlab vm stop test-1
```

If the guest is hung and the test requires forced poweroff:

```text
vmlab vm stop test-1 --force
```

On QEMU, forcing a stop of a panicked `guest-memory` VM discards its memory;
collect first.

`vm status` reports `exit_reason` after the VM stops: `poweroff`, `reboot`,
`halt`, `crash` (bhyve triple fault), `panic` (QEMU pvpanic), `forced`,
`signal`, `suspend`, `tpm-exited` (the VM's swtpm didn't start, or ended first) or `error`,
with the raw `exit_status`. A guest reboot,
including one after a panic, ends the VM on both hypervisors.

Destroy a stopped disposable VM:

```text
vmlab vm destroy test-1
```

### 8.3 A TPM for the guest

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

### 8.4 arm64 guests (experimental)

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
- Emulated VMs have no 9P share, passthrough, TPM or `vm stats`. Crash dumps,
  `run analyze`, the GDB stub, SSH and package access work as for amd64.
- Boot takes about a minute. A guest that is still booting may not react to
  `vm stop`; check `vm status` before using `--force`. Other vmlab commands
  wait while `vm stop` does.
- Timing, memory-ordering and hardware-driver results from an emulated guest
  are not evidence about real arm64 hardware.

Building only `kernel` and its modules is enough: each `vm start` installs the
kernel's kernel and modules in the guest. Copy or register the cross-built
`sys/GENERIC` directory from an approved import root.

## 9. Use the hybrid access channels

### 9.1 SSH for normal work

Set the private key once, in the environment or in
`~/.config/vmlab/client.toml` (or under `XDG_CONFIG_HOME`). `-i` overrides both,
and the environment overrides the file. The key stays with the client:

```text
export VMLAB_IDENTITY=$HOME/.ssh/vmlab
```

```toml
identity = "~/.ssh/vmlab"
```

Wait until the guest accepts commands, then run one:

```text
vmlab vm wait test-1 --ssh
vmlab vm ssh test-1 -- uname -a
```

`vm wait NAME` returns when the VM is running. With `--ssh` it also waits until
the guest runs a command, on the kernel's kernel release if it records one,
so a Linux guest that still has to reboot into its kernel isn't ready. It fails
at once when the VM stops or panics, after a minute of refused keys, or after
`--timeout` seconds (default 300), with the last error. A VM that has been
created but not started is waited for.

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

Attach interactively only when boot recovery or DDB input is needed:

```text
vmlab vm console test-1
```

Press Ctrl-] to detach. Do not open `/dev/nmdm*`, QEMU serial sockets or
QMP sockets directly. The broker must remain the only serial reader so bytes
are captured exactly once. A Linux guest's kernel console is `ttyS0`.

### 9.3 Guest package access

Guests have no route off the lab network and no DNS. To let them install
packages, run squid on the host, listening only on the bridge address, and
set `guest_proxy`. squid accepts requests only from `lab_cidr`, forwards only
to the domains in an allowlist, and caches package downloads. vmlab never
installs, starts or changes squid, the firewall or rc.conf; it only tells
guests where the proxy is and checks it from `host doctor`.

**1. Create the bridge at boot.** vmlab otherwise creates it, with the first
address of `lab_cidr`, only when the first VM starts, and squid can't listen
on an address that doesn't exist yet. vmlab reuses a bridge that exists.

```sh
# FreeBSD
sysrc cloned_interfaces+=bridge99
sysrc ifconfig_bridge99="inet 192.0.2.1/24 up"
service netif cloneup bridge99   # or reboot
```

On Linux, define the bridge with that address in systemd-networkd or netplan.

**2. Install and configure squid.** `vmlabd --print-squid-config` prints a
configuration that matches `bridge`, `lab_cidr` and `guest_proxy` (port 3128
when unset). It reads its allowlist from
`/usr/local/etc/vmlab-squid-domains.txt`, which `make install` creates with
the Debian archive and `pkg.freebsd.org`; other common sites are listed
commented out.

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
guest_proxy = "http://192.0.2.1:3128"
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

FreeBSD templates used with seed provisioning (FreeBSD guests on QEMU) need
the current `vmlab` rc.d hook for the pkg override; see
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

The command returns an artifact directory. Confirm that `collection.json`
contains `"savecore_ok": true`, `"verified": true`, and `"clear_ok": true`.
`savecore_ok` reports successful extraction by whichever method was used, and
`method` names the dump method.

- `dump-disk`: the controller extracts `vmcore.N` and `info.N` with savecore
  on FreeBSD hosts or a built-in savecore-compatible reader on Linux hosts,
  and verifies them before clearing the dump header.
- `kdump`: it mounts the dump disk's ext4 filesystem read-only and copies the
  newest `/var/crash` directory written since the VM started into `kdump/`.
- `guest-memory`: it writes `vmcore.kdump` over QMP and verifies its header.

For the dump-disk methods, the pre-extraction ZFS snapshot or file-backend
`raw/dump.raw` copy remains preserved, and `collection.json` records the
`dump_snapshot` or `dump_copy` location.

Restart the VM and verify it is reachable:

```text
vmlab vm start panic-1
vmlab vm ssh panic-1 -- uname -a
```

Analyze the preserved core:

```text
vmlab run analyze panic-1
```

For a separately built driver, pass its loadable module. A sibling
`MODULE.ko.debug` file is required:

```text
vmlab run analyze panic-1 \
  --module /var/tmp/vmlab-imports/BUILD_SHA/MODULE.ko
```

The controller accepts the pair only from an allowed import root, hashes and
copies it into the run artifact, and issues `add-kld` before requesting the
panic string and backtraces.

Linux guests are analyzed with `crash` and the kernel's `vmlinux`, which
writes `crash.txt` (`sys`, `bt`, `log`, `ps`, `bt -a`). It loads the symbol
set's `lib/modules` unless `--module` files are given; for Linux a sibling
`.ko.debug` is optional because modules can carry their own debug info.

`analysis.json` records the `analyzer` and whether the report is
`conclusive`. If the analyzer is not installed on this host, `run analyze`
fails with a message naming the run directory, which is ready for offline
analysis with the recorded symbols.

Review `kgdb.txt` or `crash.txt` in the returned artifact directory. Triage in
this order:

1. Panic string.
2. Current or faulting thread.
3. First useful frame above panic and trap machinery.
4. Driver-owned frames.
5. Other interrupt, taskqueue, teardown, or lock-related threads.
6. Symbol warnings or corrupt frames that make the result inconclusive.

Clean a disposable run only after verifying the artifacts or deciding they
are no longer needed:

```text
vmlab run clean panic-1
```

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

## 12. JSON automation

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

## 13. Troubleshooting

### `make` appears to do nothing

The default target runs `go build` for all four binaries under `bin/`. Go
reuses cached build results when sources and dependencies are unchanged.
`make install` installs the binaries already in `bin/` and the service files
for the host OS; it builds only when a binary is missing, so it doesn't need
Go on root's `PATH`. Run `make` after changing the source, before
`sudo make install`.

### `host doctor` still prints JSON

Run it without the global flag:

```text
vmlab host doctor
```

`vmlab --json host doctor` deliberately emits JSON.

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

Confirm the daemon configuration points to the expected public key, restart
the daemon, and restart the VM so preparation can inject the key and
key-only root SSH policy. Pass the matching private key with `-i`.

### The control socket says permission denied

The socket belongs to the `socket_group` (default `vmlab`). The client
explains which case applies:

- You were added to the group after this login session began. Log in again,
  or run `newgrp vmlab` in the shell that runs `vmlab`.
- You are not in the group. An administrator adds you with
  `pw groupmod vmlab -m USER` (FreeBSD) or `usermod -aG vmlab USER` (Linux),
  and then you log in again.

### A guest clock is off by the host's UTC offset

bhyve runs every guest with its RTC in UTC (`-u`), which FreeBSD guests
without `/etc/wall_cmos_clock` and Linux guests expect. Releases before this
change used bhyve's default of local time, so a VM started by one is off by
the host's offset. Stopping and starting it again fixes the clock, which
then jumps forward or back by that offset. A FreeBSD template that contains
`/etc/wall_cmos_clock` now runs off by the offset instead; remove that file
from the template. QEMU guests already used a UTC RTC and are unaffected.

### Console output is garbled or duplicated

Do not run `cu` or another reader against `/dev/nmdmNB` or a QEMU serial
socket. Stop the VM and ensure only `vmlab` owns its console. The
controller's broker configures nmdm in raw/no-echo mode and must be the
exclusive endpoint owner.

### `vm start` says the root file system is damaged

After a panic, reset or forced stop, the guest's root file system is unclean.
For a FreeBSD guest on a FreeBSD host, `vm start` runs `fsck_ffs -p` on it
before the host mounts it, which skips a clean file system and repairs what an
interrupted one is expected to need. The host kernel would otherwise mount it
read-write as it is. For a Linux guest on QEMU, `vm start` runs `e2fsck -p`
before writing the kernel's modules into the root: it replays the journal a
panic leaves behind, which ext4's clean flag doesn't show.

If it needs more than that, `vm start` fails without mounting it or starting
the VM. Read the output with `vm logs NAME` (`fsck`), then either examine the
disk or repair it:

```text
vmlab vm start NAME --repair
```

`--repair` runs `fsck_ffs -y` (FreeBSD) or `e2fsck -fy` (Linux), which can remove damaged files, so don't use it
on a disk that is evidence of a file system bug. The check itself changes an
unclean disk too. `run collect` copies the last output as `fsck.log`; collect
before restarting a VM whose dump you need.

### VM restart reports existing bridge membership

Current versions detect existing membership and reuse it. If this occurs with
an older installed binary, run `make` and `sudo make install`, and restart
`vmlabd`.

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
`analysis.json` also indicates. Verify that the run's recorded symbol
manifest (and, for Linux, `release`) belongs to the kernel the guest ran and
retain the raw artifacts.

## 14. Operational boundaries

The current release supports local amd64 UEFI FreeBSD GPT/UFS and Linux
cloud-init guests on FreeBSD/bhyve and Linux/QEMU-KVM hosts, file copies or
ZFS clones, host-only networking, SSH/SCP, brokered serial, dedicated raw dump
disks, guest-memory dumps on QEMU, and batch kgdb or crash reports.

It does not configure NAT, DHCP, remote controller access, installer ISOs,
ZFS-root guests, or an MCP transport. PCI passthrough requires both an exact
administrator allowlist entry and host boot-time `ppt` reservation (bhyve) or
vfio-pci binding (QEMU).

## 15. Protocol and verification

Socket messages use protocol version 2, and durable records use state schema
version 2. Version 1 records are read as FreeBSD guests on bhyve. Missing or
unsupported versions are rejected. See the
[testing guide](testing.md) for local checks and native acceptance prerequisites.
