# vmlab Architecture

## 1. Overview

`vmlab` is a local, layered control system for disposable FreeBSD and Linux
kernel debugging environments on FreeBSD/bhyve or Linux/QEMU-KVM hosts. It
separates procedural guidance, unprivileged user interaction, privileged policy
enforcement, and hypervisor processes.

```text
AI coding agent or operator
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
        +-- vmlab-supervise -- [swtpm] -- bhyve | qemu-system-*
        |                              (QMP: qemu/qmp.sock, qemu/qmp-events.sock)
        |
        +-- vmlab-console -- /dev/nmdmNB | qemu/serial.sock
                    |
                    +-- append-only serial.log
                    +-- group-restricted console.sock

Client-side only:
  vmlab vm ssh/push/pull -- ssh/scp -- host-only guest address
```

The agent skill explains how to use this system. It does not confer privilege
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

The daemon injects SSH public keys: the host's `ssh_authorized_keys` file and
the creating user's key, which `vm create` sends as key text and the VM record
keeps. The client reads that key from the user's files; the daemon validates
the line (a known key type, no `authorized_keys` options) and never opens a
path a lab user names. The private key is used only by the unprivileged
`vmlab` client when it starts `ssh` or `scp`. Private key material never
crosses the controller socket.

## 3. Components

### 3.1 `vmlab`

The CLI maps subcommands to typed JSON controller requests. It renders either
human-readable output or complete JSON responses.

Most commands are controller RPCs. The hybrid commands are split:

- `vm ssh` first retrieves validated VM status, then executes `/usr/bin/ssh`
  locally.
- `vm push` and `vm pull` retrieve validated VM status, then execute
  `/usr/bin/scp` locally.
- `vm console` retrieves a controller-owned Unix socket path and performs
  bidirectional terminal forwarding locally.
- `run test` is orchestrated by the client alone (`internal/client/runtest.go`),
  from the same pieces: `vm status`, `vm start` and `vm wait --ssh`, one ssh
  that writes a wrapper under `/var/tmp/vmlab-test/ID/` and starts it with
  `nohup`, then a poll every 5 seconds of the VM's status and, over ssh, of
  the wrapper's `status` file, which it writes by rename once the command
  ends. The poll also compares the guest's boot ID (Linux `boot_id`, FreeBSD
  `kern.boot_id`, or `kern.boottime` on releases without it) with the one
  recorded at launch, so a reboot ends the wait. Both shell snippets go to
  `sh -s` on stdin, because root's login shell may be csh. A VM that
  leaves `running`, or a serial log showing a panic or oops after the
  test's console line while SSH fails, ends it as `panicked`. A VM stopped
  with no panic after that line is `rebooted` when a reboot stopped it and
  the line is there, and `stopped` when a power-off, halt or `vm stop` did.
  Results
  come back over scp; `run collect` and `run analyze` are the usual RPCs,
  used only for a VM that has stopped. The daemon sees nothing new, and the
  client reads one value from the guest, the exit status, which it
  validates.

The console client switches its terminal into raw mode and uses Ctrl-] as the
detach character.

### 3.2 `vmlabd`

The root daemon:

- loads and validates configuration, filling hypervisor-dependent defaults;
- creates state, artifact, and runtime directories with set-group-ID mode
  `2750`, so the lab group can read and traverse them but never plant or
  rename entries that root-owned helpers later open;
- at startup, repairs unsafe permissions left by earlier releases (see
  [SECURITY.md §3](../SECURITY.md));
- at startup, moves symbol sets from earlier releases into the kernel store
  (section 5.5);
- at startup, records the effective settings in
  `state_root/applied-config.json` (section 12.2);
- binds the control socket with group read/write permission;
- accepts one newline-terminated JSON request per connection, and reads the
  caller's user and groups from the socket's peer credentials, refusing the
  connection if it can't (`internal/peer`);
- handles one request at a time, behind an internal lock;
- returns one structured JSON response.

Durable state files are written atomically so daemon restarts do not expose
partially written manifests. Stopping the daemon never cancels the request in
progress: its host commands, and any cleanup after a failure, run to the end,
and the daemon exits after it. Requests still waiting for the controller are
refused with a message to retry. Every host command has a timeout by program
(at most 30 minutes, for checking a guest disk or extracting its dump) and an
output limit, so a restart waits for the current request's remaining
commands, each within its own bound, rather than indefinitely. On FreeBSD, `rc.d/vmlabd` starts the daemon
through daemon(8), which sends its stderr to syslog. On Linux, `systemd/vmlabd.service` runs it with
`KillMode=process`, so guests and their sockets survive a controller restart
as they do with the rc script. The daemon creates its runtime directory
itself: a systemd `RuntimeDirectory` would be reset to root:root at every
start, closing console sockets to the lab group.

### 3.3 `vmlab-supervise`

The supervisor launches bhyve or QEMU and writes a durable exit record. It
executes only `/usr/sbin/bhyve`, an allowlisted QEMU binary
(`/usr/bin/qemu-system-x86_64`, `/usr/local/bin/qemu-system-x86_64`,
`/usr/libexec/qemu-kvm`), or an allowlisted emulator
(`/usr/local/bin/qemu-system-aarch64`, `/usr/bin/qemu-system-aarch64`, and
the `qemu-system-x86_64` paths for emulated amd64 guests). The
only other programs it runs are swtpm (section 3.8) and, for i386 guests,
`/usr/sbin/bhyveload`. The controller records and
verifies the supervisor PID rather than trusting an arbitrary PID. This lets
it distinguish a live owned VM from stale state or PID reuse. Identity uses
procstat on FreeBSD and `/proc/PID/exe` plus `/proc/PID/cmdline` on Linux.

FreeBSD may report the executable path as `-` if the installed supervisor was
replaced while an older process remained active. In that case the controller
also validates the exact supervisor command name. Linux reports a replaced
executable with a ` (deleted)` suffix, which is accepted for the same path.

The exit record has a portable `reason`. bhyve statuses map to `reboot` (0),
`poweroff` (1), `halt` (2), `crash` (3, triple fault), `error` (4) and
`suspend` (5). For QEMU, the supervisor watches a dedicated QMP event socket
and maps the last `SHUTDOWN` reason and any `GUEST_PANICKED` event to
`poweroff`, `reboot`, `panic`, `forced`, `signal` or `error`. A child killed
by a signal records `signal`. A TPM that failed to start, or ended before
the hypervisor, records `tpm-exited`.

Some guests must reboot once to install a new kernel (section 7.4). To tell
that reboot from a panic, the guest writes `VMLAB-REBOOT` to sector 0 of its
dump disk first. Nothing else uses that sector. If the marker is present, the
supervisor clears it and restarts the hypervisor once (`--reboots 1`). Any
other reboot ends the VM.

A marker left by an earlier run is cleared when the supervisor starts. A
reboot after the TPM ended is never repeated. QEMU restarts reconnect to the
console broker, which keeps logging across them.

An i386 guest can't boot from bhyve's 64-bit UEFI firmware. Before each run,
the supervisor runs `bhyveload -m MEM -c /dev/nmdmNA -d DISK NAME`. This
creates the VM and loads the kernel the guest's own loader chooses. bhyve
then runs without `-l bootrom`. If bhyveload fails, the run records `error`,
and the controller destroys any VM object it left.

### 3.4 `vmlab-console`

The console broker owns the host side of the guest serial port:

- On bhyve it is the sole owner of `/dev/nmdmNB`; bhyve owns the matching
  `/dev/nmdmNA`. The broker configures its endpoint in raw/no-echo mode
  before forwarding data.
- On QEMU it listens on `qemu/serial.sock` in the VM runtime directory, and
  QEMU's serial chardev connects to it as a client. The broker is ready before
  QEMU starts, so no early boot output is lost.

It performs two functions concurrently:

- Every guest byte is appended to `serial.log`, which is rotated to
  `serial.log.1` at 16 MiB so a guest can't fill the runtime directory.
- At most one interactive client receives output and may submit input through
  `console.sock`.

Additional interactive connections are rejected. This prevents competing
readers from splitting panic output and prevents tty echo feedback loops.

Both helpers detach themselves (`--detach --pidfile PATH --output LOG`): they
re-execute in a new session with standard input from `/dev/null`, output
appended to a log, and the child's PID written to the pidfile. daemon(8) is
not used for helpers, so the same start path works on both hosts.

### 3.5 Agent skill

The installed `vmlab` skill contains the safe crash workflow, command
reference, host differences, per-guest triage order, and escalation rules. It
directs the agent to read `host doctor` capabilities and use the structured
client rather than direct bhyve, bhyvectl, QEMU, QMP, ip, ifconfig, ZFS,
mdconfig, losetup, mount, savecore, kgdb or crash commands.

`make install` puts the skill under `share/vmlab/skills/vmlab`, and
`make install-skill` links a user's agent skills directory to it, so the
skill an agent reads is the installed release's.

### 3.6 Engine and platform

Host differences sit behind two interfaces in `internal/controller`. A
**platform** is the host OS (FreeBSD or Linux). An **engine** is the
hypervisor. Each VM picks its engine when it is created: the host's native
one (bhyve on FreeBSD, QEMU on Linux), or the one the request's
`hypervisor` names. QEMU emulates an architecture the host can't run, and on
a bhyve host it emulates the host's own when asked for, if
`allow_emulation` is set. Capabilities list, for each architecture, the
hypervisors that can run it and whether they emulate. The VM records the choice (`hypervisor`,
`emulated`), and `vm start` refuses a VM whose choice the host no longer
allows. An amd64 host runs i386 guests natively, but only under bhyve; i386
can't be emulated, since it boots with bhyveload.

An engine's features decide what a VM may have. An emulated VM gets no
passthrough or TPM; its 9P share is served by QEMU's 9P server, which is
what makes an emulated amd64 VM useful for telling bhyve's 9P server
(lib9p) apart from a guest's 9P client. An i386 VM gets no TPM or GDB stub. A dry run models the amd64 host its hypervisor is
native to.

| Engine concern | `bhyveEngine` | `qemuEngine` |
|---|---|---|
| Arguments | bhyve slots, `-l com1,nmdm`, `-G` | q35/KVM, OVMF pflash, `-gdb tcp:127.0.0.1:P` |
| Stop, force, reset | SIGTERM, `bhyvectl --force-poweroff/--force-reset` | QMP `system_powerdown`, `quit`, `system_reset` |
| Guest state | none | QMP `query-status` (`guest-panicked`) |
| Statistics | libvmmapi per-vCPU counters | QMP `query-stats` (vCPU) |
| Memory dump | unsupported | QMP `dump-guest-memory` |
| TPM device | `-l tpm,swtpm,SOCKET` (CRB) | `-tpmdev emulator`, `-device tpm-crb` |
| Firmware | `-l bootrom` (UEFI), or bhyveload for i386 | OVMF pflash |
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

### 3.8 TPM

A VM created with `--tpm swtpm` gets a TPM 2.0 device. The supervisor starts
a new swtpm process before each hypervisor run and stops it after. It runs
swtpm only from `/usr/local/bin/swtpm` or `/usr/bin/swtpm`.

- **State.** The TPM's state lives in `state_root/tpm/VM/` (mode 0700). Its
  endorsement key and NV storage persist across starts and guest reboots.
- **PCRs.** Each hypervisor run gets a fresh swtpm, so PCRs reset at every
  boot, including a provisioning reboot.
- **Isolation.** Each VM's state directory starts empty. It is never cloned
  from a template and never shared.
- **Runtime.** The socket, PID file and log are in the root-only
  `vms/VM/tpm/` runtime directory. The log is private because swtpm may write
  TPM data to it.

| Hypervisor | swtpm socket | Initialization |
|---|---|---|
| bhyve | command channel (`--server`) | swtpm initializes itself (`not-need-init`), because bhyve sends no `CMD_INIT` |
| QEMU | control channel (`--ctrl`) | QEMU initializes the TPM and shuts swtpm down when it exits |

A start waits until swtpm serves its socket. The supervisor gives swtpm 5
seconds. If swtpm ends while the hypervisor runs, the supervisor writes an
`exited` marker so `vm status` can report it at once. The run then ends as
`tpm-exited`. Before each start, the controller stops any swtpm a lost
supervisor left holding the state.

`vm tpm reset` deletes a stopped VM's TPM state, so the next start gets a new
endorsement key and empty NV storage. It needs `--confirm` for a
non-disposable VM. `host doctor` fails its `tpm:swtpm` check only when swtpm
is missing and a VM or template asks for a TPM.

## 4. Storage model

Storage operations are centralized in `internal/controller/storage.go`.
`storage_backend` selects `zfs` (the compatible default) or `file`. New VM and
template records identify their backend; absent backend fields in schema-v1
records mean ZFS. Exact resource validation rejects backend or root mismatches
rather than reinterpreting existing state. Changing the configured backend
does not migrate existing VMs.

With `storage_backend = "file"`, storage on any local filesystem (UFS, ext4,
xfs) is:

```text
STATE_ROOT/storage/
├── templates/TEMPLATE.raw       private template copy
└── vms/VM/
    ├── disk.raw                 independent full system-disk copy
    └── dump.raw                 dedicated raw dump image
```

Creation checks free space first and fails cleanly if allocation cannot
finish. Neither backend grows the guest filesystem when an imported disk is
padded to a larger size.

### 4.1 File storage invariants

- Images are written in full and synced before they are published. A
  published image never replaces an existing one.
- A failed copy removes its temporary files.
- After a crash, leftover `.image-*` staging files or unregistered VM
  directories may remain. They are never used as ready resources. The
  administrator inspects and removes them.
- Administrator-configured root aliases are resolved once at startup.
- Paths below the storage root reject symlinks and image hard links.
- Images passed to host tools must be private, with one link.
- Imports are opened once through their allowed root and copied from that
  handle, on both backends.
- ZFS creation allows existing shared parents, but never reuses an existing
  template or VM dataset.
- Startup permission repair covers a file storage root outside `state_root`.
  Guest-owned 9P shares are excluded.

### 4.2 Temporary block devices

Guest preparation and collection temporarily attach a raw image as a block
device.

| Host | Device | Discovery |
|---|---|---|
| FreeBSD | vnode-backed md device (`mdconfig`) | `mdconfig -l -v` |
| Linux | loop device with partition scanning (`losetup --partscan`) | `losetup --list --json` |

- Attachments are found by backing filename, never by saved unit numbers.
- Mount provisioning then uses the same GPT/UFS preparation code as ZFS.
- The devices are detached before the hypervisor opens the raw image files.
- Retry after interrupted preparation recovers only mounts at the VM's
  expected mountpoint.
- A foreign mount, or a failed unmount or detach, blocks reuse. Detach never
  uses force.
- GENERIC includes md support, and `mdconfig` loads `geom_md` when needed.
  No `mdconfig_*` entries in `/etc/rc.conf` and no loop-device setup are
  needed.

### 4.3 File collection

File collection durably copies the stopped VM's dump into the artifact
directory's `raw/dump.raw`. It extracts from that copy through a temporary
read-only device (or directly, for the built-in reader) and clears the
original only after successful extraction, verification, and extraction-device
cleanup. `collection.json` identifies the preserved copy. VM destruction
retains collected artifacts. Same-second retries use fixed-width numeric
suffixes (`VM-TIMESTAMP-000001`); artifact lookup matches the exact VM name
and orders timestamp and retry fields numerically.

### 4.4 ZFS layout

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

### 4.5 Controller files

Controller files use the configured roots:

```text
/var/db/vmlab/
├── templates/*.json
├── kernels/*.json               named kernels (manifests)
├── generations/VM/N.json        a VM's build generations; cache.json
├── store/sha256/XX/HASH         kernel files by content, root-only
├── vms/*.json
├── storage/                     file backend images (section 4)
├── tpm/VM/                      persistent swtpm state, mode 0700
├── seeds/VM/seed.img            CIDATA seed disk (seed provisioning)
├── seeds/VM/payload.img         VMLABPAYLD kernel/module payload
├── nvram/VM.fd                  UEFI variable store (not i386 on bhyve)
├── applied-config.json          settings at vmlabd's last start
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
    ├── fsck.log                 guest root check (UFS, or ext4 on QEMU)
    ├── exit.json
    ├── qemu/                    mode 0700, QEMU only
    │   ├── qmp.sock
    │   ├── qmp-events.sock
    │   └── serial.sock
    └── tpm/                     mode 0700, TPM only
        ├── swtpm.sock
        ├── swtpm.pid
        ├── swtpm.log
        └── exited               written if swtpm ends first
```

Seed and payload images are regenerated on every start. The UEFI variable
store is copied from `firmware_vars` on first start and persists until the VM
is destroyed; bhyve gets it as `-l bootrom,CODE,VARS`. For a Linux VM with
a TPM on bhyve, the start that creates it passes `--firmware-resets 1` to
the supervisor, which continues the VM after one unmarked guest reset in
that start only: a new store's first boot may reset once after writing
boot entries, which shim's fallback loader does only with a TPM. Other
VMs never run shim (FreeBSD's loader doesn't reset, and QEMU boots Linux
kernels directly), so they get no allowance, and an unused one can't let
a panic's reboot through. Within that first start the allowance covers
any unmarked reset, a panic's included. The supervisor writes the reason to `hypervisor.log` whenever
it ends a VM after a guest reboot.

An artifact directory contains the extracted core (`vmcore.N` and `info.N`,
`vmcore.kdump`, or `kdump/`), copied run evidence, `collection.json`, the
kernel the run used (`kernel.json`), the analyzer report (`kgdb.txt` or
`crash.txt`), and `analysis.json` as available. `run export` adds the
kernel's files under `kernel/`.

## 5. Kernels and generations

### 5.1 Kernels

A kernel is an immutable manifest. It lists files, each with a path, SHA-256
and size, plus the guest OS, architecture, release and source. The manifest
hash covers the paths and file hashes, not where the files are stored.

| Kind | Made by | Record |
|---|---|---|
| Named kernel | `kernel register`, or `vm generation pin` | `state_root/kernels/NAME.json` |
| Generation | `vm build`, and once at `vm create --build` | `state_root/generations/VM/N.json`, shown as `VM#N` |

A VM follows either a named kernel or a build. A build is a kernel build tree
plus optional out-of-tree module directories (`--modules`). `vm set-kernel`
switches a stopped VM to another named kernel or build. Generation numbers are
per VM.

### 5.2 Content store

- Each file is stored once, in `state_root/store/sha256/XX/HASH`. The store is
  root-only, and stored files are read-only.
- Sources are read only from `allowed_import_roots`, through `os.Root`.
- A file is copied into a temporary file, synced, and hashed again from the
  copy. If the hashes differ, the file changed during the copy and is
  refused. Only then is it renamed to its hash.
- A stat cache (`generations/VM/cache.json`) skips hashing source files that
  have not changed.
- Every file is checked against its hash again before it reaches a guest, a
  payload disk or an analyzer.

### 5.3 Taking a generation

`vm start` never reads the build tree. Only `vm build` and `vm create --build`
take a generation:

1. Select the kernel's files (section 3.7) and the modules in each module
   directory. A module that is also in the kernel's tree, or in two module
   directories, is refused.
2. Refuse the kernel if its files exceed `build_max_bytes` (default `4G`).
3. Check the build is complete. For FreeBSD, each kernel and module's
   `.gnu_debuglink` CRC32 must match its debug file. For Linux, the release in
   the `bzImage` header must match the modules' release. A mismatch means a
   build is under way or failed.
4. Check that every ELF file has the same architecture. Only FreeBSD kernels
   may be other than amd64.
5. Compare with the latest generation. If the manifests are equal, no new
   generation is made. Otherwise write generation N+1 and record which files
   changed.

### 5.4 Boots and runs

- Each start records the kernel it booted: its name (or `VM#N`), manifest
  hash and release.
- `vm start --generation N` makes an earlier generation current first.
- Out-of-tree modules go to `/boot/modules` on FreeBSD and to
  `lib/modules/RELEASE/extra` on Linux. On FreeBSD, `/boot/modules/.vmlab-modules`
  lists them, so a later start removes the ones the kernel no longer has.
- Debug files stay on the host unless the VM was created with
  `--guest-debug`.
- Collection copies the booted kernel's manifest into the run as
  `kernel.json`. Analysis uses that copy, so switching the VM's kernel after
  a crash does not change the analysis.
- Runs collected before kernels existed have `symbols.json`, which is read
  the same way.
- `run export` copies the run kernel's files into the run directory, under
  `kernel/`. The run directory can then be analyzed on another host.

### 5.5 Retention and garbage collection

A generation is kept while it is one of the VM's newest `generations_retain`
(default 5), the VM's current generation, or the one it last booted. Older
generations are removed after `vm build` and `vm set-kernel`. `vm destroy`
removes all of a VM's generations.

A named kernel is kept until `kernel remove`. That command refuses a kernel
a VM uses. A collected run keeps its own copy of its kernel's manifest, so
removing a kernel never breaks a run's analysis.

Garbage collection removes stored files that no named kernel, generation or
collected run lists. It runs after `kernel register`, `vm build`,
`vm set-kernel`, `kernel remove`, `vm destroy` and a failed `vm create`.
`host doctor`, `kernel list` and `vm generations` report the store's size.

**Migration.** At startup the daemon moves symbol sets from earlier releases
into the store as named kernels of the same name. It keeps each manifest
hash, points VM records at the new kernel, and then removes the old
`symbols/` and `symbol-files/` directories. Each step can be repeated, so an
interrupted migration finishes at the next start.

## 6. Resource allocation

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

## 7. Guest preparation

Before every start, the controller prepares the stopped guest offline. The
provisioning mode is fixed at creation: `mount` for a FreeBSD guest with a
UFS root on bhyve, `seed` for every other pairing, including ZFS-root
templates. `vm create --provisioning seed` picks seed for a UFS template.

`template import` reads a FreeBSD image's primary GPT (`imageRootFS`, 512-
or 4096-byte sectors, bounded entry count and size, fuzzed) and records
`root_fs`: `ufs` for a freebsd-ufs partition, `zfs` for freebsd-zfs without
one, and nothing otherwise. A ZFS root needs a kernel with ZFS: `zfs.ko`
among its files, or the `zfs` module's metadata symbol
(`_mod_metadata_md_zfs`) in the `kernel` file's ELF symbol table, which a
kernel built with `options ZFS` has. On ZFS storage, seed VMs' system disk
clones and ZFS-root template volumes have `volmode=dev`.

### 7.1 Mount provisioning

1. Run `gpart show -p` against the system-disk provider (a ZVOL or temporary md device).
2. Select only a partition whose provider is an exact child of that disk provider and
   whose type is `freebsd-ufs`.
3. Check it with `fsck_ffs -p` and keep the output in `fsck.log`. A damaged
   root is not mounted. `vm start --repair` runs `fsck_ffs -y` first.
4. Mount it temporarily as UFS beneath the VM runtime directory.
5. Install the VM's kernel and its modules into `/boot/kernel`, and
   out-of-tree modules into `/boot/modules`.
6. Replace the managed `/etc/rc.conf` block with hostname, deterministic
   address, SSH enablement, and `dumpdev=/dev/vtbd1`.
7. If configured, create root's `authorized_keys` and prepend a managed,
   key-only root SSH policy to `sshd_config`.
8. Unmount the filesystem before starting bhyve.

The disk is already a GEOM provider, so it is not attached through mdconfig.
Unknown partition layouts are rejected. Linux cannot write UFS, so this mode
requires a FreeBSD host.

### 7.2 Seed provisioning

The controller never mounts the guest root. It writes two small FAT32 images
in pure Go (`internal/fat`) and attaches them read-only. For a Linux guest on
QEMU it also writes the module tree into the root (7.3).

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
written to a payload or a guest, or read for analysis. The seed's instance ID
includes the manifest hash, so a new kernel is applied as a new cloud-init
instance.

### 7.3 Linux modules on QEMU

A Linux guest needs `lib/modules/RELEASE` before init runs. udev,
modules-load and fstab load modules long before cloud-init runs the seed
script, and vfat, needed for the seed disk and `/boot/efi`, is usually a
module. So for an ext2/3/4 root, `vm start` writes the tree before boot:

1. Read the GPT and superblock in Go to find the partition named by
   `--root-device` (`/dev/vdaN`) and recognize the file system.
2. Stop here if the file system is clean and its `RELEASE/.vmlab-manifest`
   matches the kernel.
3. Attach the disk (`losetup --partscan` or `mdconfig`; a ZVOL's partition
   device directly) and run `e2fsck -p` on the partition. This replays the
   journal a panic leaves. A root it can't fix fails the start;
   `--repair` runs `e2fsck -fy` first.
4. Index the tree with the host's `depmod -b`, out-of-tree modules
   included, on a staging tree of symlinks into the store.
5. In one `debugfs -w` session, remove the release's old tree and any
   half-installed one, write the new one owned by root, and write the
   marker last.
6. Check the result with `e2fsck -fn`.

The output goes to `fsck.log`. Other roots, and hosts without e2fsprogs,
keep the seed script's install at boot. A FreeBSD host has no `depmod`, so
there a kernel without `modules.dep`, and indexing out-of-tree modules, are
left to the seed.

Notes on e2fsprogs:

- It gets the partition device, not `DISK?offset=N`, because e2fsck drops
  the offset when it reopens the file system after replaying a journal.
- debugfs doesn't follow a symlink at the end of a path, so paths are
  absolute below the real module directory (`/usr/lib/modules` when `/lib`
  links to `usr/lib`).
- Every name read from the guest must match a conservative character set
  before it goes back to debugfs.
- debugfs exits 0 when a command fails, so its stderr is the failure report.

### 7.4 Kernel delivery

| Pairing | Delivery |
|---|---|
| FreeBSD on bhyve, mount | copied into `/boot/kernel` by mount provisioning; for i386, bhyveload then loads it |
| FreeBSD on bhyve, seed | as on QEMU; seed and payload are functions 3:1 and 3:2, and the supervisor reruns bhyveload (i386) or the firmware for the reboot |
| FreeBSD on QEMU | payload `boot/kernel/`; the rc.d hook installs it when `MANIFEST` differs and reboots once, which the supervisor allows (`--reboots 1`) |
| Linux on QEMU | direct kernel boot: `-kernel bzImage [-initrd]` with `root=DEVICE ro console=ttyS0,115200 panic=10`, `crashkernel=256M` for kdump, and any `--kernel-args`; `lib/modules/RELEASE` is written into an ext2/3/4 root before boot (7.3), and the payload carries it for other roots |
| Linux on bhyve | the guest script installs the payload's kernel and reboots once (steps below); modules as for Linux on QEMU |

On Linux on bhyve, when `uname -r` differs from the payload's release, or a
rebuild keeps the release but its manifest differs from
`/var/lib/vmlab/kernel-manifest`, the guest script:

1. installs the payload's `bzImage` as `/boot/vmlinuz-RELEASE`;
2. builds an initrd with update-initramfs or dracut, unless one is delivered;
3. makes the new kernel the default: `grub-set-default` on Debian/Ubuntu
   (with `GRUB_DEFAULT=saved`), or `grubby` on Fedora;
4. writes the reboot marker, with the kdump disk unmounted (kernels built
   without `CONFIG_BLK_DEV_WRITE_MOUNTED` refuse writes to a mounted
   device), and records the installed kernel only after that succeeds;
   without the marker it stays on the running kernel rather than reboot;
5. reboots once.

Only the guest knows whether it must reboot, so it marks the reboot itself.
A guest already running the delivered kernel writes no marker, and a later
panic still ends the VM. bhyve cannot boot a Linux kernel directly, so Linux
on bhyve needs this reboot where QEMU uses direct kernel boot.

For `kdump`, the guest script formats the dump disk
(`/dev/disk/by-id/virtio-vmlab-dump`) as ext4 on first use, mounts it at
`/var/crash`, and points kdump-tools or kexec-tools there.

### 7.5 Guest package proxy

Guests have no route off the lab network and no DNS. When `guest_proxy` is
set, guests reach package repositories through an HTTP proxy the
administrator runs. vmlab does not run the proxy. `vmlabd
--print-squid-config` prints a squid configuration for it.

- `guest_proxy` must be `http://GATEWAY:PORT`, where the gateway is the first
  address of `lab_cidr`, the bridge's address. A mistyped address cannot point
  guests anywhere else.
- The proxy can only listen once the bridge has that address, so the bridge
  must exist at boot. The controller would otherwise create it at the first
  VM start.
- vmlab only tells guest programs where the proxy is. Every setting is
  rewritten at each start and removed when `guest_proxy` is unset.

| Guest | What vmlab writes |
|---|---|
| All | an sshd `SetEnv` line with `http_proxy`, `https_proxy` and `no_proxy` (localhost and `lab_cidr`), so every SSH session gets them |
| FreeBSD | `/usr/local/etc/pkg/repos/vmlab-proxy.conf`: each `pkg+` repository gets the same URL without `pkg+` and `mirror_type: "none"`, because pkg cannot look up SRV records without DNS |
| Linux | apt `90vmlab-proxy` and a managed block in `dnf.conf`; with `guest_proxy_apt_http`, Debian archive URLs switch to plain HTTP so the proxy can cache them (apt still checks signatures) |

The switch to plain HTTP is not undone when the setting is turned off. When
`guest_proxy` is set, `host doctor` fetches `guest_proxy_probe` (default: the
Debian archive) through the proxy and reports the HTTP status.

## 8. VM startup sequence

Startup proceeds in this order:

1. Confirm the VM is not already running and was created for this host's
   hypervisor. With `--generation N`, make that generation current.
2. Create the runtime directory; on QEMU, create the private `qemu/`
   directory and the UEFI variable store.
3. For a TPM, create its directories and stop any swtpm a lost supervisor
   left running.
4. Prepare the guest offline (mount or seed).
5. Create or reuse the private bridge and tap interface (see tap ownership
   below).
6. Add the tap to the bridge only if it is not already a member.
7. Start the console broker and wait for its Unix socket.
8. Record the hypervisor program and arguments, then start the detached
   supervisor.
9. Wait for and validate the supervisor PID, and for a TPM, wait until swtpm
   serves its socket.
10. Atomically record the running VM state and the booted kernel.

**Tap ownership.** A tap the lab creates carries the owner `vmlab:<vm>`: an
`ifconfig` description on FreeBSD, or an interface alias on Linux. The older
`bhyve-lab:<vm>` owner is still recognized. An existing tap is reused only if
it carries that VM's owner, or has no owner and is already a member of the lab
bridge, as taps from earlier releases are. Otherwise the start is refused.
Destroy removes a tap only under the same rule.

Detached helpers start in a new session with standard input from `/dev/null`,
so inherited controller-client descriptors are closed. A helper cannot keep
an RPC connection open accidentally. A failed start removes a tap and broker
it created unless the hypervisor may already be running.

## 9. Hybrid control flow

### 9.1 Healthy guest

Routine work uses SSH:

```text
client -> control.sock -> validated running VM/address
client -> ssh/scp -> guest virtio-net
```

This is suitable for copying modules, loading a driver, gathering live state,
and running tests. Deployment does not imply that a panic is expected.

### 9.2 Panic and recovery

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

## 9a. Outbound network

With `outbound = "slirp"`, a VM created or set with `--network outbound`
records `network: outbound`. bhyve gets `-s 4:1,virtio-net,slirp,open,mac=`
with the lab MAC's fourth octet changed to 01, so the guest enumerates it
after the lab NIC (`vtnet1`) and passthrough keeps slots 5 and up. FreeBSD
guests get `ifconfig_vtnet1="SYNCDHCP"` in the managed rc.conf block and
Linux guests an `outbound` network-config entry matched by MAC with DHCP;
the cloud-init instance ID includes the network, so a change is applied.

The policy is `outbound_allow`, parsed by `peer.ParseAllow` when vmlabd
starts. `vm create` and `vm set` check the caller's peer credentials; every
start checks the VM's owner, whose groups come from the user database, and
refuses rather than drop the NIC. Proxy settings are decided per VM:
`sessionProxy` (sshd `SetEnv`) is off for outbound VMs, and `packageProxy`
follows `outbound_package_proxy`; `vm status` reports the latter as
`package_proxy`, derived and never stored.

With `outbound = "bridge"` the outbound NIC is a tap instead: bhyve gets
`-s 4:1,virtio-net,TAP,mac=` and QEMU a second `-netdev tap` with
`virtio-net-pci` at PCI address 0x9. The tap's name is derived, not
allocated: lab `tapN` pairs with `tap(N+16384)` (`outboundTap`), so it takes
no lab address, which follows the lab tap's unit, and needs no record
field. `attachNetwork` creates both taps at start, the outbound one in
`outbound_bridge`, under the same ownership rules as the lab tap
(`vmlab:NAME` description or alias); unlike the lab bridge, a missing
outbound bridge fails the start rather than being created. `releaseTaps`
removes both at destroy, `vm set --network lab` releases the outbound tap,
and a start that no longer needs it, as after a switch to slirp, releases
it too. Guests are configured as for slirp. `host doctor` checks the bridge
only in bridge mode: missing fails; an IPv4 subnet overlapping `lab_cidr`,
no IPv4 address, or IPv4 forwarding off warns.

## 10. Crash collection and analysis

The dedicated dump disk (raw file or ZVOL) is always the guest's second
virtio disk (`vtbd1` on FreeBSD). Seed and payload disks never displace it.
Data disks come after them: functions 3:3 to 3:7 of the dump disk's slot on
bhyve, and PCI addresses 0x10 onward on QEMU, each with serial
`vmlab-dataN`. They are sparse ZVOLs with `volmode=dev`, so the host's GEOM
never tastes them, or sparse files beside the system disk. Their paths are
derived from the VM's name and index, not stored.

Each collection writes a run directory, `artifact_root/NAME-COLLECTEDAT`
(with a `-NNNNNN` suffix when two land in one second). `run analyze` and
`run export` use the VM's newest run collected since the VM was created, so
a VM that reuses a destroyed VM's name never analyzes its runs. Runs stay
until `run remove`, which finds them only by reading `artifact_root`: a
directory counts as a run when its name parses and it holds a
`collection.json` or `vm.json` that isn't a symbolic link. Requested names
must match one of those entries, and removal goes through an `os.Root` on
`artifact_root`, so a request can't reach anything else. Removal also
destroys the run's `DUMP@collect-...` snapshot when the VM still has it,
then garbage-collects the kernel store.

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
and the run's kernel (`kernel.json`), and refuses an incomplete collection.
The analyzer receives a fixed command script over standard input:

- kgdb (FreeBSD guests): kgdb starts with only `kernel.debug`. The script
  points `solib-search-path` at a directory of the run kernel's modules and
  sets `sysroot` and `debug-file-directory` to directories that don't
  exist. It changes kgdb's working directory to the module directory too,
  because when the sysroot lookup fails, gdb next tries the module's path
  relative to the working directory, and vmlabd's is `/`. Only then does it
  open the core with `target vmcore`, and it
  prints `info sharedlibrary`, `panicstr`, all threads, and full backtraces
  for all threads, in `kgdb.txt`. Given the core on its command line, kgdb
  would load each module from the path the guest loaded it from
  (`/boot/kernel/dtrace.ko`), read on the host, and get the host's build.
  The module directory holds the kernel's own modules, its out-of-tree
  modules and `--module` files, linked by name in the VM's runtime
  directory to each module's `.ko.debug` (or to the `.ko` when there is
  none).
- crash (Linux guests): `sys` and `bt`, then module loading, then `bt`,
  `log`, `ps` and `bt -a`, in `crash.txt`. Without explicit modules, it loads
  the kernel's `lib/modules/RELEASE` with `mod -S`. For crash, the module tree
  is linked under its real names in the VM's runtime directory, since the
  store names files by hash.

The kernel's out-of-tree modules are loaded automatically: kgdb needs their
debug files, while a Linux module may carry its own. `--module` adds a module
that is not part of the kernel, and takes precedence over one of the same
name. The controller validates the `.ko` and its sibling `.ko.debug` (required
for FreeBSD, optional for Linux) against the import allowlist, hashes and
copies them into a content-addressed artifact subdirectory, and records their
origins and hashes.

The analysis manifest records the VM, guest OS, analyzer, kernel, core,
report, modules, timestamp, and `conclusive`: kgdb must print a nonzero
`panicstr`, and crash a `PANIC:` line. For kgdb it also records
`kernel_modules`, the kernel's own modules kgdb read, with their store
hashes. kgdb falls back to the host's module path for a module the run's
kernel lacks; any symbol file kgdb reads from outside the kernel and the
module directory is listed in `foreign_symbols` and makes the analysis
inconclusive, since frames in it would come from another build.

If the configured analyzer is not installed, analysis fails with a message
naming the run directory, which already holds the core, kernel manifest and
logs for offline analysis.

## 11. Lifecycle and cleanup invariants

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
  owned tap, TPM state, generations, runtime state, seed disks, UEFI variable
  store, and 9P share. It then collects unused kernel files.
- Non-disposable destruction requires explicit confirmation.
- Run cleanup applies disposable ownership rules and should follow verified
  collection or explicit evidence-discard authorization.

## 12. Go implementation contracts

### 12.1 Protocol and records

- Every socket request and response carries the protocol `version`
  (`protocol.Version`; `vmlab --json host doctor` shows it). The daemon
  checks it before any other field and rejects any version but its own.
- A refusal that the request's `confirm` would lift (destroying a
  non-disposable VM, removing a template or runs, resetting a TPM,
  initializing the host) sets `needs_confirm` in the response; the client
  asks in a terminal and sends the request again with `confirm`.
- The version goes up when a request field is added, removed, renamed or
  changes meaning, or an operation is renamed or removed; strict decoding
  would otherwise report an unknown field or misread the request. A new
  operation or a new response field needs no change: an older daemon
  answers "unknown operation", and older clients ignore the field. It goes
  up at most once between published versions, since only released clients
  and daemons can meet.
- A connection carries one newline-terminated request of at most 1 MiB.
- A VM's address is derived from its tap unit within `lab_cidr`, not
  trusted from the record: a stopped VM reports the derived address and its
  next start saves it, so changing `lab_cidr` moves every VM. Linux guests'
  cloud-init instance ID includes the address, so cloud-init applies the
  new network configuration.
- A VM record's `owner` (`uid`, and `user` as named when recorded) is the
  caller whose request created it. Records from earlier releases have none.
- Durable JSON records are written with `schema_version: 3`. Version 3
  replaced symbol sets with kernels; version 2 added guest operating systems,
  hypervisors and provisioning.
- Version 1 and 2 records are read with defaults and rewritten as version 3
  when next saved. Version 1 records mean a FreeBSD guest on bhyve, mount
  provisioning and the `dump-disk` method.
- Missing or unsupported versions are rejected without modifying the stored
  state.
- `hypervisor-argv.json` is a versioned object with the `program` and an
  `args` array.
- CLI exit codes: a failed response exits 2, a local error exits 1, and
  `vm ssh`, `vm push` and `vm pull` return the exit code of `ssh` or `scp`.
  `run test` exits 0 passed, 1 failed, 2 error (its argument errors
  too), 3 panicked, rebooted or stopped, 4 timeout.
  Supervisor setup failures exit 125.

### 12.2 Configuration

- Configuration is TOML. Unknown fields are rejected.
- **Upgrades.** vmlabd records every setting's effective value at startup,
  and whether `vmlab.toml` gave it, in `state_root/applied-config.json`,
  with the release's upgrade generation (`upgrade.Generation`).
  `vmlabd --check` from a newer release reads that record without changing
  any state (`controller.Inspect`). It compares its own effective settings
  with the record, so a changed default shows even though the file didn't
  change. It lists the upgrade notes for generations after the recorded
  one, each checked against the host. It adds host doctor's `lab-cidr`
  and `data-disks` checks when they warn; its runner allows only
  `zfs get`. And it checks each VM record against
  the current settings, with the refusals vm start applies
  (`startRefusal`), and for a move to another address. On a first
  install, before `state_root` exists, it reports only that. `vmlabd --merge-config` prints the release's example with the
  file's setting lines in place of its own, and refuses a result whose
  effective settings, or the settings the file sets, differ from the
  file's; `--comment-defaults` leaves lines that set defaults unset, and
  the check allows only those to change from the file to the default. Raise the generation for an upgrade step that settings and state
  can't show, and add a note for it in `internal/controller/upgrade.go`. A
  changed default needs neither.
- Default roots use `vmlab`: `/var/db/vmlab`, `/var/run/vmlab` and
  `zroot/vmlab`.
- `helper_root` selects the installed helper directory, for staged installs.
  It defaults to `/usr/local/libexec`.
- An omitted `artifact_root` is `state_root/artifacts`.
- `hypervisor` defaults to the host's native hypervisor. `firmware`,
  `firmware_vars`, `qemu_binary`, `kgdb` and `crash` default from it.
  `qemu_binary` is rejected for bhyve. On bhyve, `firmware_vars` defaults to
  `BHYVE_UEFI_VARS.fd` only with the default `firmware`; empty, as with a
  combined image such as `BHYVE_UEFI.fd`, VMs keep no UEFI variables.
- QEMU arguments escape commas in values.
- `host init --confirm` initializes fresh namespaces. It creates only the
  administrator-configured storage root.

### 12.3 Concurrency

- The controller handles one request at a time.
- Native bhyve statistics use cgo and the host libvmmapi header. A
  process-wide lock serializes access to its internal buffers, which are
  copied inside C before returning to Go. Other builds use QMP statistics
  only.
- The console uses a bounded queue per client. Overflow or a write timeout
  detaches a slow reader, while serial capture continues.

### 12.4 Confinement

- Guest filesystem writes and kdump copies use `os.Root`, so symlinks resolve
  only inside the mounted guest filesystem.
- Runtime directories keep lab-group console access. Temporary guest mount
  directories, QEMU and TPM socket directories, seed directories and the UEFI
  variable store stay private.

## 13. Extension points

An MCP server, if later required, should translate MCP tools into the same
typed controller protocol. It must not reimplement privileged validation.

Other possible extensions include ZFS-root guests, NAT, DHCP, installer
orchestration, qcow2 backing-file clones, a loader hook that boots a FreeBSD
payload kernel without a provisioning reboot, richer artifact schemas, serial
replay, and automated panic classification. Each must preserve the existing
trust boundary and evidence retention rules.
