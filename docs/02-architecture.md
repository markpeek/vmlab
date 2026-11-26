# vmlab Architecture

## 1. Overview

`vmlab` is a local, layered control system for disposable FreeBSD and Linux
kernel debugging environments on FreeBSD/bhyve or Linux/QEMU-KVM hosts. It
separates procedural guidance, unprivileged user interaction, privileged policy
enforcement, and hypervisor processes.

```text
Codex or operator
        |
        | vmlab CLI
        v
group-restricted control.sock
        |
        v
   vmlabd (root)
      |      |       |        |
      |      |       |        +-- file/ZFS templates, disks, dumps
      |      |       +----------- bridge/tap networking
      |      +------------------- guest preparation, dump extraction, kgdb/crash
      +-------------------------- process and resource lifecycle
        |
        +-- platform: FreeBSD | Linux      (host OS)
        +-- engine:   bhyve   | QEMU       (hypervisor)
        |
        +-- vmlab-supervise -- bhyve | qemu-system-x86_64
        |                              (QMP: qemu/qmp.sock, qemu/qmp-events.sock)
        |
        +-- vmlab-console -- /dev/nmdmNB | qemu/serial.sock
                    |
                    +-- append-only serial.log
                    +-- group-restricted console.sock

Client-side only:
  vmlab vm ssh/push/pull -- ssh/scp -- host-only guest address
```

The Codex skill explains how to use this system. It does not confer privilege
or enforce policy.

## 2. Trust boundaries

### 2.1 Trusted lab group

The configured `socket_group`, normally `vmlab`, can request VM lifecycle,
kernel injection, crash collection, and destruction of disposable lab
resources. This is a privileged operational role even though the CLI itself
runs without root.

### 2.2 Privileged controller

`vmlabd` is the security and consistency boundary. It validates typed
requests and is the only component permitted to invoke privileged host tools
for:

- bhyve lifecycle control, or QEMU lifecycle control through QMP;
- file image allocation/copying and ZFS creation, cloning, snapshots, and destruction;
- bridge and tap configuration with `ifconfig` or iproute2;
- offline UFS guest modification, and seed and payload disk generation;
- dump extraction and kgdb or crash analysis;
- helper and supervisor process management.

The controller accepts no arbitrary command string. It builds every executable
and argument vector internally.

### 2.3 Guest boundary

Guests run test kernels and must be considered untrusted. Their network is a
private, host-only subnet by default. SSH host-key persistence is disabled by
the convenience client because disposable guests reuse deterministic
addresses; these SSH helpers must not be used for machines outside the lab.
Guest-written filesystems, such as a kdump dump disk, are mounted read-only,
without journal replay, and read through `os.Root`.

QEMU runs with `-sandbox on` (no privilege elevation, spawning, or resource
control). Its QMP and serial sockets live in a root-only directory, so the lab
group cannot issue QMP commands or bypass the console broker.

### 2.4 Client credential boundary

The daemon reads and injects an SSH public key. The corresponding private key
is used only by the unprivileged `vmlab` client when it starts `ssh` or
`scp`. Private key material never crosses the controller socket.

## 3. Components

### 3.1 `vmlab`

The CLI maps subcommands to typed JSON controller requests. It renders either
human-readable output or complete JSON responses.

Most commands are controller RPCs. Three hybrid commands are split:

- `vm ssh` first retrieves validated VM status, then executes `/usr/bin/ssh`
  locally.
- `vm push` and `vm pull` retrieve validated VM status, then execute
  `/usr/bin/scp` locally.
- `vm console` retrieves a controller-owned Unix socket path and performs
  bidirectional terminal forwarding locally.

The console client switches its terminal into raw mode and uses Ctrl-] as the
detach character.

### 3.2 `vmlabd`

The root daemon:

- loads and validates configuration, filling hypervisor-dependent defaults;
- creates state, artifact, and runtime directories with set-group-ID mode
  `2750`, so the lab group can read and traverse them but never plant or
  rename entries that root-owned helpers later open;
- at startup, removes group and other write access left beneath those
  directories by earlier releases and takes ownership of entries a lab user
  created, without following symlinks, entering 9P shares, or crossing into
  a mounted guest;
- binds the control socket with group read/write permission;
- accepts one newline-terminated JSON request per connection;
- serializes controller mutations behind an internal lock;
- returns one structured JSON response.

Durable state files are written atomically so daemon restarts do not expose
partially written manifests. On FreeBSD, `rc.d/vmlabd` starts the daemon
through daemon(8). On Linux, `systemd/vmlabd.service` runs it with
`KillMode=process`, so guests and their sockets survive a controller restart
as they do with the rc script. The daemon creates its runtime directory
itself: a systemd `RuntimeDirectory` would be reset to root:root at every
start, closing console sockets to the lab group.

### 3.3 `vmlab-supervise`

The supervisor launches bhyve or QEMU and writes a durable exit record. It
executes only `/usr/sbin/bhyve` or an allowlisted QEMU binary
(`/usr/bin/qemu-system-x86_64`, `/usr/local/bin/qemu-system-x86_64`,
`/usr/libexec/qemu-kvm`). The controller records and verifies the supervisor
PID rather than trusting an arbitrary PID. This lets it distinguish a live
owned VM from stale state or PID reuse. Identity uses procstat on FreeBSD and
`/proc/PID/exe` plus `/proc/PID/cmdline` on Linux.

FreeBSD may report the executable path as `-` if the installed supervisor was
replaced while an older process remained active. In that case the controller
also validates the exact supervisor command name. Linux reports a replaced
executable with a ` (deleted)` suffix, which is accepted for the same path.

The exit record has a portable `reason`. bhyve statuses map to `reboot` (0),
`poweroff` (1), `halt` (2), `crash` (3, triple fault), `error` (4) and
`suspend` (5). For QEMU, the supervisor watches a dedicated QMP event socket
and maps the last `SHUTDOWN` reason and any `GUEST_PANICKED` event to
`poweroff`, `reboot`, `panic`, `forced`, `signal` or `error`. A child killed
by a signal records `signal`.

With `--reboots 1 --reboot-disk DUMP`, the supervisor starts the hypervisor
once more after a guest reboot, which is bhyve exit status 0 or a QEMU
`guest-reset` shutdown, but only if the guest first wrote `VMLAB-REBOOT` to
the first sector of its dump disk. FreeBSD dumps are written at the end of
the disk and ext4's superblock starts at byte 1024, so that sector is free.
The supervisor clears the marker before rerunning, and clears any stale
marker at startup. Every unmarked reboot, including one after a panic, ends
the VM as before. The controller grants this for guests that install a
delivered kernel through their own boot loader (section 6.4). QEMU restarts
reconnect to the console broker, which keeps logging across them.

### 3.4 `vmlab-console`

The console broker owns the host side of the guest serial port:

- On bhyve it is the sole owner of `/dev/nmdmNB`; bhyve owns the matching
  `/dev/nmdmNA`. The broker configures its endpoint in raw/no-echo mode
  before forwarding data.
- On QEMU it listens on `qemu/serial.sock` in the VM runtime directory, and
  QEMU's serial chardev connects to it as a client. The broker is ready before
  QEMU starts, so no early boot output is lost.

It performs two functions concurrently:

- Every guest byte is appended to `serial.log`.
- At most one interactive client receives output and may submit input through
  `console.sock`.

Additional interactive connections are rejected. This prevents competing
readers from splitting panic output and prevents tty echo feedback loops.

Both helpers detach themselves (`--detach --pidfile PATH --output LOG`): they
re-execute in a new session with standard input from `/dev/null`, output
appended to a log, and the child's PID written to the pidfile. daemon(8) is
not used for helpers, so the same start path works on both hosts.

### 3.5 Codex skill

The installed `vmlab` skill contains the safe crash workflow, command
reference, host differences, per-guest triage order, and escalation rules. It
directs Codex to read `host doctor` capabilities and use the structured client
rather than direct bhyve, bhyvectl, QEMU, QMP, ip, ifconfig, ZFS, mdconfig,
losetup, mount, savecore, kgdb or crash commands.

### 3.6 Engine and platform

Host differences live in `internal/controller` behind two interfaces. An
`engine` is a hypervisor. A `platform` is the host operating system and knows
nothing of the hypervisor. The platform is the host's own. The engine is
chosen per VM (`selectEngine`): the `hypervisor` setting (default: `bhyve` on
FreeBSD, `qemu` on Linux) for guests of the host's architecture, and emulation
with QEMU for others when `allow_emulation` is set. An engine's `features`
decide what a VM may have. A dry run models the amd64 host its hypervisor is
native to.

| Engine concern | `bhyveEngine` | `qemuEngine` |
|---|---|---|
| Arguments | bhyve slots, `-l com1,nmdm`, `-G` | q35/KVM, OVMF pflash, `-gdb tcp:127.0.0.1:P` |
| Stop, force, reset | SIGTERM, `bhyvectl --force-poweroff/--force-reset` | QMP `system_powerdown`, `quit`, `system_reset` |
| Guest state | none | QMP `query-status` (`guest-panicked`) |
| Statistics | libvmmapi per-vCPU counters | QMP `query-stats` (vCPU) |
| Memory dump | unsupported | QMP `dump-guest-memory` |
| Doctor | bhyve tools, `vmm` and `nmdm` | `/dev/kvm`, QEMU version, OVMF variables |

| Platform concern | `freebsdPlatform` | `linuxPlatform` |
|---|---|---|
| Network | `ifconfig`, tap description | iproute2, tap alias |
| Image attachment | `mdconfig`, `mount` | `losetup --partscan`, `findmnt`, `mount` |
| Process identity | procstat | `/proc` |
| FreeBSD dumps | savecore | built-in reader (`internal/kerneldump`) |
| FreeBSD guest preparation | mount the guest's UFS root | seed disk |
| Doctor | storage tools, `tuntap` and `bridge` | storage tools, `/dev/net/tun`, bridge, sysctls, vfio-pci binding |

`testdata/*.golden` records the commands, hypervisor arguments, checks and
capabilities of both hosts. `VMLAB_UPDATE_GOLDEN=1 go test` rewrites them;
review the difference as a change in behaviour.

Pure argument builders and parsers have no build tags, so both hosts' code is
unit-tested on either OS. Shared policy above the interfaces (validation,
allocation, storage ownership, collection ordering) is identical on both.

`host doctor` returns `checks` and a `capabilities` block: hypervisor, host
OS, storage backend, guest operating systems, dump methods, installed
analyzers, and gdb-stub support.

The QMP client (`internal/qmp`) negotiates capabilities, runs synchronous
commands, and reads events, with each message bounded to 4 MiB. The
controller opens a fresh connection to `qmp.sock` per operation; the
supervisor alone holds `qmp-events.sock`.

### 3.7 Guest operating systems

Templates, kernels and VMs record `guest_os` (`freebsd` or `linux`). A VM
also records its hypervisor, provisioning mode (`mount` or `seed`), MAC
address, dump method, Linux root device and kernel arguments. These are fixed
at creation and validated again whenever state is read.

| Guest | Kernel files | Dump methods | Analyzer |
|---|---|---|---|
| FreeBSD | `kernel`, `kernel.debug`, `.ko`/`.ko.debug` | `dump-disk` | kgdb (`kgdb.txt`) |
| Linux | `bzImage`, `vmlinux`, optional `System.map`, `config`, `initrd`, `lib/modules/RELEASE` | `guest-memory` (QEMU), `kdump` | crash (`crash.txt`) |

The first listed dump method is the default for the host. A request for a
method the host and guest do not support is rejected.

## 4. Storage model

Storage operations are centralized in `internal/controller/storage.go`.
`storage_backend` selects `zfs` (the compatible default) or `file`. New VM and
template records identify their backend; absent backend fields in schema-v1
records mean ZFS. Exact resource validation rejects backend or root mismatches
rather than reinterpreting existing state.

With `storage_backend = "file"`, storage on any local filesystem (UFS, ext4,
xfs) is:

```text
STATE_ROOT/storage/
├── templates/TEMPLATE.raw       private template copy
└── vms/VM/
    ├── disk.raw                 independent full system-disk copy
    └── dump.raw                 dedicated raw dump image
```

Images are fully written, synced, and published without replacement only after
completion. Failed copies remove their temporary files. Abrupt process death
can leave `.image-*` staging files or unregistered VM directories; these are
never treated as ready resources and require administrator inspection before
removal. Administrator-configured root aliases are resolved once at startup;
private storage paths below those roots reject symlinks and image hard links.
Images must have one link and private permissions when passed to host tools.
Imports are opened once through their allowed root and copied from that handle
for both backends. ZFS creation allows existing shared parents but never reuses
an existing template or VM dataset. Startup permission repair includes custom
file storage roots outside `state_root`, while guest-owned 9P shares are excluded.

Guest preparation and collection temporarily attach a raw image as a block
device: a vnode-backed md device on FreeBSD, or a loop device with partition
scanning on Linux. Mount provisioning then uses the same GPT/UFS preparation
code as ZFS. `mdconfig -l -v` or `losetup --list --json` discovers attachments
by backing filename rather than trusting saved unit numbers. Retry recovers
only mounts at the VM's expected mountpoint, and detach never uses force. The
hypervisor opens the raw image files after preparation detaches them.

File collection durably copies the stopped VM's dump into the artifact
directory's `raw/dump.raw`. It extracts from that copy through a temporary
read-only device (or directly, for the built-in reader) and clears the
original only after successful extraction, verification, and extraction-device
cleanup. `collection.json` identifies the preserved copy. VM destruction
retains collected artifacts. Same-second retries use fixed-width numeric
suffixes (`VM-TIMESTAMP-000001`); artifact lookup matches the exact VM name
and orders timestamp and retry fields numerically.

Assuming the default ZFS root, a VM uses:

```text
zroot/vmlab
├── templates
│   └── TEMPLATE                 ZVOL
│       └── @ready               immutable clone source
└── vms
    └── VM                       non-mounting container filesystem
        ├── disk                 cloned system-disk ZVOL
        └── dump                 dedicated raw dump ZVOL
```

The container is a filesystem because ZFS volumes cannot have children. The
system disk and dump device are sibling ZVOLs beneath it. Recursive destruction
can therefore target one validated VM container. ZVOLs appear under
`/dev/zvol/` on both FreeBSD and OpenZFS on Linux.

Controller files use the configured roots:

```text
/var/db/vmlab/
├── templates/*.json
├── kernels/*.json               named kernels (manifests)
├── generations/VM/N.json        a VM's build generations; cache.json
├── store/sha256/XX/HASH         kernel files by content, root-only
├── vms/*.json
├── seeds/VM/seed.img            CIDATA seed disk (seed provisioning)
├── seeds/VM/payload.img         VMLABPAYLD kernel/module payload
├── nvram/VM.fd                  QEMU UEFI variable store
├── shares/VM/                   optional 9P share
└── artifacts/VM-TIMESTAMP/

/var/run/vmlab/
├── control.sock
└── vms/VM/
    ├── hypervisor-argv.json
    ├── hypervisor.pid
    ├── hypervisor.log
    ├── console.pid
    ├── console.sock
    ├── console-broker.log
    ├── serial.log
    ├── exit.json
    └── qemu/                    mode 0700, QEMU only
        ├── qmp.sock
        ├── qmp-events.sock
        └── serial.sock
```

Seed and payload images are regenerated on every start. The UEFI variable
store is copied from `firmware_vars` on first start and persists until the VM
is destroyed.

An artifact directory contains the extracted core (`vmcore.N` and `info.N`,
`vmcore.kdump`, or `kdump/`), copied run evidence, `collection.json`, the
analyzer report (`kgdb.txt` or `crash.txt`), and `analysis.json` as
available.

## 5. Resource allocation

VM names are validated lowercase identifiers. From existing durable VM state,
the controller assigns the first free:

- nmdm unit;
- tap interface number, skipping any tap that already exists on the host;
- deterministic address beginning at host 10 in `lab_cidr`.

The MAC address is derived from the tap unit as the locally administered
`02:76:6d:00:HH:LL`, so it is unique among lab VMs and stable across starts.
Seed network configuration matches the guest interface by this MAC.

The controller validates that derived datasets remain below `zfs_root`, that
interface and PCI identifiers contain only accepted syntax (`B/S/F` for bhyve,
`DDDD:BB:SS.F` for QEMU), and that debug ports are unprivileged.

## 6. Guest preparation

Before every start, the controller prepares the stopped guest offline. The
provisioning mode is fixed at creation: `mount` for a FreeBSD guest on bhyve,
`seed` for every other pairing.

### 6.1 Mount provisioning

1. Run `gpart show -p` against the system-disk provider (a ZVOL or temporary md device).
2. Select only a partition whose provider is an exact child of that disk provider and
   whose type is `freebsd-ufs`.
3. Mount it temporarily as UFS beneath the VM runtime directory.
4. Install registered kernel and module artifacts into `/boot/kernel`.
5. Replace the managed `/etc/rc.conf` block with hostname, deterministic
   address, SSH enablement, and `dumpdev=/dev/vtbd1`.
6. If configured, create root's `authorized_keys` and prepend a managed,
   key-only root SSH policy to `sshd_config`.
7. Unmount the filesystem before starting bhyve.

The disk is already a GEOM provider, so it is not attached through mdconfig.
Unknown partition layouts are rejected. Linux cannot write UFS, so this mode
requires a FreeBSD host.

### 6.2 Seed provisioning

The controller never mounts the guest root. It writes two small FAT32 images
in pure Go (`internal/fat`) and attaches them read-only. For a Linux guest on
QEMU it also writes the module tree into the root (6.3).

- The seed disk, label `CIDATA`, is a cloud-init NoCloud source with
  `meta-data`, `user-data` and `network-config` (version 2, a static address
  matched by MAC). For FreeBSD guests it also carries the managed `rc.conf`
  block, sshd settings and public key under `vmlab/`, read by the `vmlab`
  rc.d hook in `guest/freebsd`. For Linux guests, cloud-init applies the
  hostname, key and an sshd drop-in, then its `bootcmd` runs
  `vmlab/linux-guest.sh` from the seed disk at every boot.
- The payload disk, label `VMLABPAYLD`, carries the kernel files the guest
  installs and a `MANIFEST` containing the kernel manifest hash.

Kernel files are re-verified against their recorded hashes before they are
written to a payload or a guest, or read for analysis. The seed's instance ID includes the manifest hash, so a
new kernel is applied as a new cloud-init instance.

### 6.3 Linux modules on QEMU

A Linux guest booted directly by QEMU needs `lib/modules/RELEASE` before init
runs: udev, modules-load and fstab mounts load modules long before cloud-init
runs the seed script, and vfat, which the seed disk and `/boot/efi` need, is
usually a module. So before each start, for an ext2/3/4 root, `vm start`:

1. reads the GPT and superblock itself to find the root partition named by
   `--root-device` (`/dev/vdaN`) and recognize the file system;
2. skips the rest if the file system is clean and its
   `RELEASE/.vmlab-manifest` matches the kernel;
3. attaches the disk (`losetup --partscan` or `mdconfig`; a ZFS volume's
   partition device directly) and runs `e2fsck -p` on the partition,
   replaying the journal a panic leaves. A root it can't fix fails the
   start; `--repair` runs `e2fsck -fy` first. e2fsprogs gets the partition
   device, not `DISK?offset=N`, because e2fsck drops the offset when it
   reopens the file system after replaying a journal;
4. indexes the tree with the host's `depmod -b` on a staging tree of
   symlinks into the store, when the host has `depmod`;
5. in one `debugfs -w` session, removes the release's old tree and any
   half-installed one, writes the new one owned by root, and writes the
   marker last. Paths are absolute below the real module directory
   (`/usr/lib/modules` when `/lib` links to `usr/lib`, since debugfs doesn't
   follow a symlink at the end of a path). Every name read from the guest
   must match a conservative character set. debugfs exits 0 when a command
   fails, so its stderr is the failure report;
6. checks the result with `e2fsck -fn`.

The output is in `vm logs` as `fsck`. Other roots, and hosts without
e2fsprogs, keep the seed script's install at boot.

### 6.4 Kernel delivery

| Pairing | Delivery |
|---|---|
| FreeBSD on bhyve | copied into `/boot/kernel` by mount provisioning |
| FreeBSD on QEMU | payload `boot/kernel/`; the rc.d hook installs it when `MANIFEST` differs and reboots once, which the supervisor allows (`--reboots 1`) |
| Linux on QEMU | direct kernel boot: `-kernel bzImage [-initrd]` with `root=DEVICE ro console=ttyS0,115200 panic=10`, `crashkernel=256M` for kdump, and any `--kernel-args`; `lib/modules/RELEASE` is written into an ext2/3/4 root before boot (6.3), and the payload carries it for other roots |
| Linux on bhyve | when `uname -r` differs, or a rebuild keeps the release but its manifest differs from `/var/lib/vmlab/kernel-manifest`, the guest script installs the payload's `bzImage` as `/boot/vmlinuz-RELEASE`, builds an initrd (update-initramfs or dracut) unless one is delivered, makes it the default with `grub-set-default` (Debian/Ubuntu, `GRUB_DEFAULT=saved`) or `grubby` (Fedora), and reboots once, marked; modules as above |

Only the guest knows whether it must reboot, so it marks the reboot itself.
A guest already running the delivered kernel writes no marker, and a later
panic still ends the VM. bhyve cannot boot a Linux kernel directly, so Linux
on bhyve needs this reboot where QEMU uses direct kernel boot.

For `kdump`, the guest script formats the dump disk
(`/dev/disk/by-id/virtio-vmlab-dump`) as ext4 on first use, mounts it at
`/var/crash`, and points kdump-tools or kexec-tools there.

## 7. VM startup sequence

Startup proceeds in this order:

1. Confirm the VM is not already running and was created for this host's
   hypervisor.
2. Create the runtime directory; on QEMU, create the private `qemu/`
   directory and the UEFI variable store.
3. Prepare the guest offline (mount or seed).
4. Create or reuse the private bridge and tap interface. A tap the lab creates
   carries the owner `vmlab:<vm>`: an `ifconfig` description on FreeBSD or an
   interface alias on Linux. The older `bhyve-lab:<vm>` owner is still
   recognized. An existing tap is reused only if it carries that VM's owner,
   or has no owner and is already a member of the lab bridge, as taps from
   earlier releases are; otherwise the start is refused. Destroy removes a tap
   only under the same rule.
5. Add the tap to the bridge only if it is not already a member.
6. Start the console broker and wait for its Unix socket.
7. Record the hypervisor program and arguments, then start the detached
   supervisor.
8. Wait for and validate the supervisor PID.
9. Atomically record the running VM state.

Detached helpers start in a new session with standard input from `/dev/null`,
so inherited controller-client descriptors are closed. A helper cannot keep
an RPC connection open accidentally. A failed start removes a tap and broker
it created unless the hypervisor may already be running.

## 8. Hybrid control flow

### 8.1 Healthy guest

Routine work uses SSH:

```text
client -> control.sock -> validated running VM/address
client -> ssh/scp -> guest virtio-net
```

This is suitable for copying modules, loading a driver, gathering live state,
and running tests. Deployment does not imply that a panic is expected.

### 8.2 Panic and recovery

Serial remains independent of guest networking:

```text
bhyve: guest kernel -> COM1 -> nmdm A/B -----------> console broker -> serial.log
QEMU:  guest kernel -> ttyS0 -> chardev -> serial.sock -^       |
                                                                +-> console client
```

When the kernel panics, SSH may terminate immediately, but the broker continues
capturing panic text, dump progress, DDB interaction, and reboot messages.
With the `guest-memory` method, QEMU's pvpanic device and `panic=pause` stop
the guest's vCPUs instead: the VM phase stays `running` and `guest_state`
reports `guest-panicked` until collection or a debugger decides what happens
next.

An example watcher polls durable state and bounded broker logs. It emits a
terminal notification and debugging guidance without automatically collecting,
rebooting, or otherwise resolving the operator's DDB/GDB-versus-dump choice.

## 9. Crash collection and analysis

The dedicated dump disk (raw file or ZVOL) is always the guest's second
virtio disk (`vtbd1` on FreeBSD). Seed and payload disks never displace it.

Collection follows the VM's dump method:

- `dump-disk`: requires a stopped VM. It snapshots the dump dataset (or copies
  the raw dump file) and extracts with `savecore -k` on FreeBSD hosts, which
  preserves the original dump header. On Linux hosts the built-in
  `internal/kerneldump` reader locates the FreeBSD kernel dump at the end of
  the device, accepts it only when magic, version, parity and the leading and
  trailing headers agree, and writes `vmcore.N` and `info.N`. It requires
  nonempty `vmcore.*` and `info.*` files, then clears the live dump header
  (`savecore -c`, or the reader's equivalent).
- `kdump`: requires a stopped VM. It snapshots or copies the dump disk, mounts
  its ext4 filesystem read-only (`ext2fs` on FreeBSD), and copies the vmcore
  and dmesg of the newest crash directory written since the VM started into
  `kdump/`. Nothing is cleared; older directories are ignored by time.
- `guest-memory`: requires a running VM. It runs QMP `dump-guest-memory` with
  the seekable `kdump-raw-zlib` format into `vmcore.kdump`. QEMU before 8.2
  rejects that format, so the controller falls back to the flattened
  `kdump-zlib` format and reassembles it with `internal/flatdump`, as
  `makedumpfile -R` does. It then force-stops the guest and verifies the
  kdump or ELF signature.

A failed extraction, verification, or clear leaves the VM out of the
collected phase, while the pre-extraction snapshot or raw copy preserves
evidence. The artifact metadata records the method and all three outcomes.

Analysis locates the newest matching artifact directory, the extracted core,
and the registered debug kernel, and refuses an incomplete collection. The
analyzer receives a fixed command script over standard input:

- kgdb (FreeBSD guests): `panicstr`, all threads, and full backtraces for all
  threads, in `kgdb.txt`.
- crash (Linux guests): `sys`, `bt`, module symbols, `log`, `ps` and `bt -a`,
  in `crash.txt`. Without explicit modules, it loads the kernel's
  `lib/modules/RELEASE` with `mod -S`.

The analysis manifest records the VM, guest OS, analyzer, kernel, core,
report, modules, timestamp, and `conclusive`: kgdb must print a nonzero
`panicstr`, and crash a `PANIC:` line. When `--module` is supplied, the
controller validates the `.ko` and its sibling `.ko.debug` (required for
FreeBSD, optional for Linux) against the import allowlist, hashes and copies
them into a content-addressed artifact subdirectory, records origins and
hashes, and loads them (`add-kld` or `mod -s`) before inspection commands.

If the configured analyzer is not installed, analysis fails with a message
naming the run directory, which already holds the core, kernel manifest and
logs for offline analysis.

## 10. Lifecycle and cleanup invariants

- Running status requires a live, identity-verified supervisor.
- A live supervisor PID file can repair stale durable phase state.
- A stopped process causes status to record its exit status and reason and
  stop the console broker.
- Graceful stop signals only the verified supervisor (bhyve) or sends QMP
  `system_powerdown` (QEMU), then waits up to 10 seconds, or 30 for
  an emulated VM.
- Forced stop uses the scoped bhyvectl operation for the named VM, or QMP
  `quit`.
- Reset ends the VM on both hypervisors, because a guest reboot does; start
  the stopped VM explicitly afterward.
- Destroy refuses a running VM.
- Destroy stops the console broker, releases a remaining bhyve VMM object, and
  then removes the VM's validated storage directory or ZFS container, its
  owned tap, runtime state, seed disks, UEFI variable store, and 9P share.
- Non-disposable destruction requires explicit confirmation.
- Run cleanup applies disposable ownership rules and should follow verified
  collection or explicit evidence-discard authorization.

## 11. Extension points

An MCP server, if later required, should translate MCP tools into the same
typed controller protocol. It must not reimplement privileged validation.

Other possible extensions include ZFS-root guests, NAT, DHCP, installer
orchestration, qcow2 backing-file clones, a loader hook that boots a FreeBSD
payload kernel without a provisioning reboot, richer artifact schemas, serial
replay, and automated panic classification. Each must preserve the existing
trust boundary and evidence retention rules.

## Go implementation contracts

All socket requests and responses require `version: 2`, which adds optional
`guest_os`, `root_device`, `kernel_args` and `dump_method` request fields.
Durable JSON objects are written with `schema_version: 2`; version 1 records
are read with defaults (a FreeBSD guest on bhyve, mount provisioning,
`dump-disk`). Missing or unsupported versions are rejected without modifying
the stored state. `hypervisor-argv.json` is a versioned object containing the
`program` and an `args` array.

Configuration is TOML with unknown fields rejected. `helper_root` selects the
installed helper directory and defaults to `/usr/local/libexec`. An omitted
`artifact_root` is derived from `state_root`. `hypervisor` defaults to the
build platform's native hypervisor, and `firmware`, `firmware_vars`,
`qemu_binary`, `kgdb` and `crash` default from it; `qemu_binary` and
`firmware_vars` are rejected for bhyve. QEMU arguments escape commas in
values. Native bhyve statistics use cgo and the host libvmmapi header. A
process-wide lock serializes access to its internal buffers, which are copied
inside C before returning to Go. Other builds use QMP statistics only.

The console uses a bounded per-client queue. Overflow or a write timeout detaches
a slow reader while serial capture continues. Guest writes use `os.Root` to
confine symlink resolution to the mounted guest filesystem.

Fresh namespaces can be initialized with `host init --confirm`; only the
administrator-configured storage root can be created. Runtime directories
preserve lab-group console access while temporary guest mount directories,
QEMU socket directories, seed directories and the UEFI variable store remain
private.
