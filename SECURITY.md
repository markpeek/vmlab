# vmlab Security Model

vmlab runs disposable VMs for kernel and driver debugging on FreeBSD/bhyve
and Linux/QEMU-KVM hosts. This document defines what vmlab protects, against
whom, how, and where the known limits are. It covers both host platforms; the
differences are listed in section 5.

## 1. Scope

| In scope | Out of scope |
|----------|--------------|
| The root daemon `vmlabd`, its helpers `vmlab-supervise` and `vmlab-console`, and the `vmlab` client | Multi-tenant isolation between lab users |
| Lab users (the `socket_group`, default `vmlab`) attacking the daemon through the control socket | Hosts shared with untrusted local users outside the lab group, beyond the file and socket permissions below |
| Guests, which run untrusted test kernels, attacking the host | Remote or network APIs: vmlab has none |
| Host files and processes that vmlab creates, reads or signals | Hypervisor vulnerabilities themselves (bhyve, QEMU, KVM, vmm) |
| | Security of the guest operating systems, templates and kernel sources the administrator approves |
| | NAT, DHCP, routing or firewalling of the lab network (vmlab configures none of them) |

## 2. Trust levels

1. **Administrator (root).** Installs vmlab and writes `vmlab.toml`. That file
   chooses the storage roots, import roots, bridge, subnet, passthrough
   allowlist and analyzers. It is trusted.
2. **vmlabd (root).** Holds all privilege. It runs host tools, owns storage and
   networking, and starts the helpers.
3. **Lab users (members of `socket_group`).** Trusted to run experiments, not
   with root. They can only send protocol requests to `control.sock` and
   attach to a VM's `console.sock`.
4. **Guests.** Untrusted. A guest kernel may be deliberately broken or
   malicious, and anything a guest writes is treated as hostile input.

## 3. Lab users → daemon

- **Single entry point.** `control.sock` is mode 0660, owned by root and the
  lab group. Each connection carries one newline-terminated JSON request of at
  most 1 MiB. The protocol version must match exactly, and unknown operations,
  unknown fields and trailing data on the line are rejected, so a request
  from a client of another version is refused rather than partly
  understood. Anything after the newline is ignored.
- **Peer identity, recorded but not enforced.** The daemon reads each
  caller's user and groups from the socket (`LOCAL_PEERCRED` on FreeBSD,
  `SO_PEERCRED` and `SO_PEERGROUPS` on Linux), as the kernel recorded them at
  `connect(2)`. A connection whose credentials can't be read is refused.
  `vm create` and `run start` record the caller as the VM's `owner`, shown by
  `vm status` and copied into the run's `vm.json`. VMs created before this
  have no owner. Only outbound network is refused based on the owner: a
  start checks the owner against `outbound_allow`, and an ownerless VM
  can't have outbound network. The daemon logs
  connection errors to syslog or the journal, but not requests, so there is
  still no per-request record of who did what.
- **No shell.** Host commands run from fixed paths with argument arrays,
  never through a shell. The controller's commands go through
  `internal/runner`, where absolute paths are a convention the code keeps,
  not a check. A few run outside it, also with argument arrays: the
  supervisor starts the hypervisor, `bhyveload` and swtpm itself, the
  detach step re-executes the helper, and the client runs `ssh` and `scp`.
- **Bounded commands.** The controller handles one request at a time, so a
  host tool that hangs on crafted input would stall every lab user. Each
  command has a timeout by program, and is killed once its stdout or stderr
  passes 64 MiB:
  - 30 minutes for the tools that parse guest disks and dumps (`savecore`,
    `fsck_ffs`, `e2fsck`);
  - 15 minutes for each `kgdb` or `crash` run;
  - 10 minutes for `zfs`, `debugfs` and `depmod`;
  - 5 minutes for mounting and attaching images;
  - 2 minutes for everything else.

  A killed command fails its step, and nothing after it treats the step as
  done: a dump that wasn't extracted stays on its device. A guest memory
  dump over QMP is bounded separately, at 30 minutes.
- **Input validation.**
  - VM, template and kernel names: `^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`, at
    most 48 characters.
  - ZFS datasets: confined to `zfs_root`.
  - Sizes and the lab CIDR: validated.
  - Linux kernel arguments: space-separated words of `[A-Za-z0-9_.,:=/+@-]`,
    at most 512 characters.
  - Root devices and kernel releases: restricted patterns.
  - Passthrough devices: must be in `allowed_passthrough`, using bhyve `B/S/F`
    or Linux `DDDD:BB:SS.F` syntax for the host's hypervisor.
  - GDB ports: unprivileged, bound to `127.0.0.1`, and unique across VMs.
  - SSH public keys from clients: the key text, never a path. One line of a
    known type (`ssh-ed25519`, `ssh-rsa`, ECDSA or security-key types)
    whose data names the same type, an optional comment of printable UTF-8
    (no C0 or C1 controls and no bidi or other format characters), at most
    8 KiB, and no `authorized_keys` options, so a lab user can't add
    `command=`, `from=` or `environment=` to a guest. The host's
    `ssh_authorized_keys` file is held to the same rule. The daemon never
    opens a key path a lab user names, so it can't be made to copy a
    root-only file into a guest the user can read.
- **Confined imports.**
  - Templates, kernel build trees and module directories, and analysis
    modules are read only from
    `allowed_import_roots`, opened through `os.Root`, so a symlink swapped in
    after the check cannot escape the root.
  - Kernel files are stored by hash in a root-only content store, hashed
    from the stored copy, and re-hashed before each use: guest
    preparation, payload disks, analysis.
  - Analysis modules are hashed and copied through a single file handle, so
    the bytes analyzed are the bytes hashed.
  - Each file is opened without blocking and must be regular by fstat, so a
    FIFO swapped into an import root can't hang the daemon.
  - Root still parses these files: `depmod` reads lab modules' metadata into
    Linux guest roots, and `kgdb` or `crash` load lab `.ko` files during
    analysis.
- **State is not trusted for policy.** VM records are re-validated on every
  load: storage paths, devices against the current allowlist, guest settings,
  MAC and kernel arguments. Editing a state file cannot bypass policy. A
  record that fails these checks is listed by `vm list` as `unloadable`,
  with the reason, and otherwise refused.
- **Process identity.** Before signalling or trusting a PID read from a
  pidfile, the daemon checks all of:
  - the executable is the expected helper: by `procstat -b` on FreeBSD, or by
    `/proc/PID/exe` on Linux, where a path ending in ` (deleted)` also
    matches after an upgrade replaced the binary. On FreeBSD, when procstat
    can't report the path (it prints `-`), the command name and argv[0]
    are accepted instead; Linux has no such fallback;
  - the process arguments contain a path unique to that VM;
  - its real and effective user is the controller's user (root in production).

  A reused PID, or a lab user's look-alike process, therefore never passes.
- **Filesystem hygiene.**
  - Managed storage paths refuse symlinks in every component.
  - Images must be private regular files with a single link.
  - At startup the daemon removes group and world write from the state,
    artifact, runtime and storage trees, and takes ownership of entries it did
    not create. It does this without following symlinks or crossing file
    systems.
  - Reports and records are written by atomic replacement, never through an
    existing path. A few files are written in place, all in root-only
    directories: `fsck.log`, a VM's copy of the UEFI variable store, and
    kdump copies.
- **Destructive operations are explicit.** Destroying a non-disposable VM,
  removing a template, and `host init` all require `--confirm`.

### What lab users can do

The lab group is a privileged group by design. Any member can:

- boot arbitrary kernels and use allowlisted passthrough devices;
- consume host memory, CPUs and disk through templates, VM disks and dumps.
  The administrator can cap each VM's vCPUs and memory (`max_cpus`,
  `max_memory`), the memory of all running VMs (`max_running_memory`) and
  data disks (`max_data_disks`, `max_data_disk_size`,
  `max_data_disk_total`), but not per user. Templates, system disks and dumps
  have no quota;
- read every collected artifact, including crash dumps that contain guest
  memory;
- stop, reset, collect and destroy any disposable VM, including other users'
  VMs (the owner is recorded, but not enforced);
- delete any collected run with `run remove --confirm`, including other
  users' crash dumps.

Add only trusted users to the lab group.

## 4. Guests → host

### Hypervisor containment

| | FreeBSD/bhyve | Linux/QEMU |
|---|---|---|
| Hypervisor runs as | root | root |
| Sandbox | bhyve's Capsicum sandbox | `-sandbox on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny` (seccomp) |
| Binaries the supervisor may run | `/usr/sbin/bhyve`; `/usr/sbin/bhyveload` for i386 guests; allowlisted swtpm; `qemu-system-aarch64` and `qemu-system-x86_64` with `allow_emulation` | allowlisted `qemu-system-x86_64` and `qemu-kvm` paths; allowlisted swtpm; `qemu-system-aarch64` with `allow_emulation` |
| Guest devices | UEFI bootrom (none for i386); virtio disks, net, 9p; LPC serial on nmdm; TPM (`-l tpm`); GDB stub; allowlisted passthru | UEFI pflash; q35, virtio disks, net, 9p, pvpanic; serial chardev; TPM (tpm-crb); GDB stub; allowlisted vfio-pci. Emulated arm64 guests use QEMU's `virt` machine |

A hypervisor escape yields root on both platforms (see section 6).

`--gdb PORT` listens on `127.0.0.1`, where every local user can reach it,
not only the lab group. It reads and writes the guest's memory and
registers, so on a shared host it gives any local user control of that
guest.

### Control channels

- **FreeBSD.** The nmdm console device is opened only by the console broker.
- **Linux.** QEMU's QMP control socket, QMP event socket and serial socket live
  in a 0700 root-only `qemu/` directory inside the VM's runtime directory.
  Sockets accept connections as soon as they are bound. Only the 0700 parent
  directory stops lab users from using QMP (which can write files anywhere) or
  posing as the guest's serial port.
- **Both platforms.** Lab users reach the console only through
  `console.sock`, which allows one interactive client. Every byte of guest
  output is logged; what the client types is not.

### Guest-controlled data the host parses

| Data | Where | Protection |
|------|-------|------------|
| Template UFS root (mount provisioning, FreeBSD guests on bhyve) | host kernel UFS, read-write | Mounted `nosuid,noexec`: while it is mounted, the guest's root mode replaces the mount point's 0700, so a lab user may reach its files, but can't run a setuid binary planted there. Reads and writes go through `os.Root`, so symlinks cannot redirect them. Each file is opened without blocking and must be regular by fstat, since a guest can put a FIFO where a file is expected and an open would hang the daemon. Files read are capped at 1 MiB and directories at 4096 entries. `fsck_ffs -p` checks the file system first, and a damaged one is not mounted. The host kernel and `fsck_ffs`, as root, still parse the image. |
| Linux guest ext2/3/4 root (Linux guests on QEMU) | `e2fsck` and `debugfs` (e2fsprogs, userspace), read-write, as root | Not mounted: e2fsprogs works on the partition device. vmlabd reads the GPT and superblock itself first and leaves other roots to the guest. `e2fsck -p` runs before anything is written, and a root it can't fix stops the start. Names read from the guest's module directory must match a conservative character set before they go back to debugfs; otherwise a name with spaces or quotes could become a second command, such as one copying a host file into the guest. debugfs output is capped at 64 MiB like every command's, and the trees it lists are then bounded in depth and size. `e2fsck -fn` checks the result. e2fsprogs still parses the image as root. |
| Guest partition tables | host kernel: GEOM tastes md devices and zvols on FreeBSD, `losetup --partscan` on Linux; `gpart show`; vmlabd's own GPT reader | The host kernel parses a guest's partition table whenever its disk is attached. vmlabd's GPT reader for Linux roots skips the CRC checks and the backup GPT, so it can disagree with the kernel's view; it only chooses where e2fsprogs looks. |
| Data disks | none | Not parsed. Their zvols have `volmode=dev`, so GEOM never tastes them, and file-backend data disks are never attached on the host. They are not mounted, collected or read. They are sparse, so a guest that fills them uses storage-root space up to their declared size, capped by `max_data_disk_total`; `host doctor` warns when that cap exceeds the free space. |
| Linux dump disk (kdump) | host kernel ext4/ext2fs, read-only | Mounted `ro,noload,nosuid,nodev,noexec` on Linux and `ro,nosuid,noexec` ext2fs on FreeBSD. Files are copied through `os.Root`, opened without blocking and regular by fstat, not by the guest's directory entry. Together they may not exceed the guest's memory plus 25% and 64 MiB, since a sparse file can claim more than the disk holds. Only the newest crash directory is copied, by its guest-set mtime, which picks a dump rather than protecting anything. |
| FreeBSD dump device | `savecore`, as root | Parses the raw dump the guest wrote. Bounded by the 30-minute timeout; a dump it can't extract stays on the device. |
| FreeBSD kernel dump headers | `internal/kerneldump` (Go) | Bounds and parity checks, version and block-size checks, and identical leading and trailing headers. Fuzzed (`FuzzLocate`). The header's strings go into `info.N` filtered to printable text, with the version string's later lines indented, so they can't drive a terminal or add a line that passes for one of the file's fields. |
| vmcores under analysis | `kgdb` or `crash`, as root | Parse guest memory and lab-supplied modules. Bounded by the 15-minute timeout and the 64 MiB output cap. |
| Flattened kdump records | `internal/flatdump` (Go) | Per-record size cap of 1 GiB, and no record may end past the guest's memory plus 25% and 64 MiB, which bounds the sparse output and the disk it allocates. Truncated input is rejected. |
| Serial output | console broker, `serial.log` | Rotated at 16 MiB to `serial.log.1`, so a guest printing in a loop uses at most 32 MiB of the runtime directory (tmpfs on Linux). `vm logs` and `run collect` read only the last 4 MiB of each log. `hypervisor.log` is written by the hypervisor directly and is not rotated; a guest has little control over it, but it can grow. |
| Reboot marker (dump disk sector 0) | supervisor | Grants at most the configured number of restarts (normally 1) and is cleared before use. A run that `vm stop` has signalled is never restarted, so a guest can't answer bhyve's ACPI power button by rebooting with the marker set. |
| 9p share | host directory `state_root/shares/NAME` (0700) | The barrier is the 0700 `shares/` parent: the guest owns what is inside each share. That mode is set when the directory is created and not rechecked, and permission repair skips the shares tree. The daemon only removes a share, without following symlinks. |

Seed provisioning, used for every pairing except UFS-root FreeBSD guests on
bhyve, never mounts a guest root on the host. On ZFS storage a seed VM's
system disk, and a ZFS-root template's volume, have `volmode=dev`, so the
host's GEOM doesn't taste their partition tables either; a guest pool named
like the host's (`zroot`) never appears to the host's `zpool import`. It writes FAT images built in Go from
validated values only. For Linux guests on QEMU, vmlabd also writes the
kernel's module tree into an ext2/3/4 root with e2fsprogs, as above.

### Network

- The lab bridge is host-only. vmlab adds no NAT, DHCP or routes on it.
- **Outbound VMs** (`outbound = "slirp"`, user guide 12.6) get a second NIC
  from bhyve's slirp backend, which NATs them to the internet with the
  host's address. Only users on `outbound_allow` may ask for it (empty: root
  only), checked against the caller's socket credentials at `vm create` and
  `vm set`, and against the VM's owner at every start, so access ends when
  the owner's does. It limits who may give a VM outbound access, not who
  may use it: any lab user can open a running VM's console. A guest kernel under test then has the host's network
  reach: anything the host can connect to, including the host's own
  services through slirp, unless the administrator blocks the slirp helper
  (user `nobody`) with the pf rule the guide gives; `host doctor` warns until
  `outbound_host_blocked` says so. vmlab writes no firewall rules. Outbound
  VMs' SSH sessions don't get the proxy variables.
- **Bridge mode** (`outbound = "bridge"`) instead puts the outbound NIC on a
  tap in the administrator's `outbound_bridge`. Guest traffic then goes
  through the host's IP forwarding and the administrator's NAT and DHCP;
  what guests reach, including the host itself, is decided only by the
  administrator's firewall, which the guide gives by the guests' subnet.
  Forwarding is for every interface, so the firewall must also stop
  lab-only guests, which can route through the host's lab address, from
  being forwarded; the guide's rules do.
  vmlab creates and destroys only the taps it owns, never the bridge, and
  never enables forwarding; `host doctor` warns when forwarding is off and
  until `outbound_host_blocked` is set. Bridge mode carries any IP
  protocol, and also serves emulated guests, whose QEMU runs as root.
- With `guest_proxy` set, guests are told to use an HTTP proxy that the
  administrator runs on the bridge address (squid, from
  `vmlabd --print-squid-config`). For VMs without outbound networking, the
  proxy is the only way off the lab network. Its source ACL and domain allowlist are the administrator's
  policy: a guest can fetch anything from an allowed domain, so keep the list
  short. HTTPS is tunnelled, so squid sees host names but not content. The
  generated configuration uses `dstdomain -n`, so a request for a bare IP
  address is never matched by its reverse DNS name, which whoever owns the
  address controls. vmlab
  validates that `guest_proxy` names the bridge address, and never installs
  or configures the proxy.
- Guests can reach any host service that listens on the bridge address or on
  all interfaces. vmlab does not firewall the bridge.
- On Linux, `host doctor` reports when `ip_forward` or
  `bridge-nf-call-iptables` is on, but changes neither.
- `vm ssh`, `vm push` and `vm pull` disable host-key checking for disposable
  guests. Use them only on the private lab network.
- They also override the user's `~/.ssh/config` wherever it could reach back
  from a hostile guest: no agent or X11 forwarding, no port forwards, no
  shared master connection, no proxy, and no local or remote command.
- A guest authorizes the host's `ssh_authorized_keys` and the key of the
  user who created it. Each start rewrites root's `authorized_keys`, so a
  removed key is revoked at the next start. A VM created with `--no-ssh-key`
  keeps its template's keys while no key reaches it.
  "Creator" here means whichever key the client sent. The daemon records
  the connecting user as `owner`, but it doesn't tie the key to that user,
  and every lab user can see each VM's key and its comment in
  `vm status --json`. Other lab users can't SSH in with their own keys, but
  this is not isolation: any lab user can still use its console, stop it or
  destroy it (see "What lab users can do").

### Passthrough

Passthrough gives the guest DMA access. It depends on the host IOMMU, the
administrator's allowlist and, on Linux, binding the device to vfio-pci, which
`host doctor` checks. bhyve also requires boot-time reservation (`pptdevs`).

### Emulated guests

With `allow_emulation`, guests of another architecture, and amd64 guests
created with `--hypervisor qemu` on a FreeBSD host, run under QEMU's software emulation. QEMU's documentation says not to rely on that mode for
guest isolation. On a FreeBSD host QEMU also runs as root with no sandbox:
`-sandbox` is Linux-only and QEMU doesn't use Capsicum. A guest that escapes
the emulator is root on the host, so run only trusted kernels in emulated VMs.

The setting is off by default, and `host doctor` warns when it is on: the
`emulation:isolation` check shows WARN and the result reads "host is ready,
with warnings". Emulated
VMs can't have passthrough or TPM; the refusal is repeated whenever their
state is read. They can have a 9P share: QEMU's 9P server runs inside the
emulator, which is root on the host either way, and serves only the VM's
private directory under `state_root` with `security_model=mapped-xattr`, so
guest ownership and modes are kept in `user.virtfs.*` extended attributes
rather than applied to the host files. With `emulated_9p = "passthrough"`
QEMU applies them to the host files instead, as bhyve's lib9p does, so a
guest can leave setuid-root files in its share; the 0700 `shares/` parent
keeps lab users from reaching them. To spot a QEMU without the FreeBSD fix,
`host doctor` searches the emulator binary for the `/proc/self/fd/%d` string
it uses; this reads a host binary, not guest data.

### i386 guests

bhyveload runs as root and loads an i386 guest's kernel from its disk. Doing
that, it parses the guest's UFS file system and runs the guest's Lua loader
scripts. It enters Capsicum before it reads the disk.

On hosts with `hw.splitlock_force=1`, which stable/15 sets by default, bhyve's
vCPU threads take #AC on split locks, and vmm leaves that on inside the
guest. i386 guests then panic. vmlab refuses to start them until it is 0. The
setting applies to every process on the host, not just bhyve.

### TPM

A VM's TPM is swtpm, a software TPM the supervisor runs as root for that VM
only. Its state, the VM's TPM identity, is in a root-only directory under
`state_root/tpm`, and its socket and log are in a root-only directory under
the VM's runtime directory. The host's own TPM is never passed to a guest:
guests would read and change the host's PCRs, NV storage and lockout state.
`run collect` copies swtpm's log, never its state. swtpm may write TPM data
to the log, so the copy in the run's artifacts stays root-only, like the
original, while the rest of the run is readable by the lab group.

## 5. Platform differences

| Area | FreeBSD | Linux |
|------|---------|-------|
| Service | rc.d script using `daemon(8)`, with stderr sent to syslog. The daemon keeps root's group, not the lab group. `vmlabd_socket_group` sets the group of `/var/run/vmlab` before the daemon starts, and the daemon then applies `socket_group` from `vmlab.toml`, so set both to the same group. rc.d tracks `daemon(8)`, which restarts a vmlabd that exits on its own after five seconds (`-R 5`) | systemd unit with `KillMode=process`, so guests outlive daemon restarts, and `Restart=on-failure`. Its `NoNewPrivileges=yes` adds little to a service that already runs as root |
| Process identity | `procstat -b`, `-c`, `-s` | `/proc/PID/exe`, `cmdline`, `status` |
| Tap ownership | interface description `vmlab:NAME` (legacy `bhyve-lab:NAME` accepted) | interface alias `vmlab:NAME`. Taps owned by other tools are skipped at allocation and never destroyed. A tap with no description that is already a member of the lab bridge is also treated as owned, for taps made by earlier releases |
| VMM objects and consoles | matched by VM name only: `bhyvectl --destroy` runs whenever `/dev/vmm/NAME` exists, even if another bhyve tool, such as vm-bhyve, made it. nmdm units have no ownership check either | not applicable |
| Image attachment | `mdconfig`, found by backing file | `losetup`, found by backing file |
| Guest file systems mounted on the host | UFS read-write (mount provisioning), ext2fs read-only (kdump), both `nosuid,noexec` | ext4 read-only (kdump), `nosuid,nodev,noexec` |
| Guest file systems written with e2fsprogs | Linux guest roots on QEMU (no `depmod`) | Linux guest roots on QEMU |
| Hypervisor sandbox | Capsicum | seccomp |

## 6. Known gaps

In priority order:

1. **QEMU and bhyve run as root.** QEMU's privilege drop (`-run-with user=`)
   is not implemented.
2. **No guest-to-host filtering on the lab bridge.** Restrict traffic with pf
   or nftables so the host initiates SSH to guests and guests cannot reach
   host services. With `guest_proxy`, allow guests to reach only the proxy
   port on the bridge address. Keep state for the host's outgoing
   connections first (`pass out all` in pf, `ct state established,related
   accept` in nftables): a block on the lab subnet otherwise also drops the
   replies to vmlabd's SSH, which then hangs while ping still works.
3. **Host parsing of guest data.** The host kernel parses guest file systems
   for mount provisioning (UFS) and kdump collection (ext4), and the
   partition table of every guest disk it attaches. The check before a UFS
   mount catches crash damage, not a crafted image, whose clean flag skips
   it. For Linux guests on QEMU, e2fsprogs parses the ext4 root as root, in
   userspace; a crafted image can still attack it. Root tools also parse
   guest dumps: `savecore` the raw dump device, `kgdb` and `crash` the
   vmcore. Timeouts and output caps bound how long they can be held, not
   what a crafted input can do to them. FreeBSD guests prepared by seed
   (`--provisioning seed`, and every ZFS-root template) and guest-memory
   dumps avoid the file-system parsing; Linux guests on bhyve
   avoid their root, but capture crashes only by kdump, so the host mounts
   their dump disk.
4. **GDB stubs are open to every local user.** `--gdb` listens on
   `127.0.0.1` with no authentication, so any local user, in the lab group or
   not, can read and write that guest's memory and registers.
5. **One request at a time.** The controller serializes requests, so a slow
   one delays every lab user, for as long as its commands' timeouts allow.
   `hypervisor.log` is not rotated.
6. **No per-user enforcement, per-user quotas or audit trail** within the lab group.
   The daemon knows which user sent each request and records a VM's owner,
   but it allows every lab user the same operations and logs no requests.

## 7. Reporting

Report suspected vulnerabilities privately to the maintainers rather than in a
public issue. Include the host platform, hypervisor, vmlab version or commit,
and reproduction steps.
