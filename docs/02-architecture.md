# bhyve Lab Architecture

## 1. Overview

`bhyve-lab` is a local, layered control system for disposable FreeBSD kernel
debugging environments. It separates procedural guidance, unprivileged user
interaction, privileged policy enforcement, and hypervisor processes.

```text
Codex or operator
        |
        | bhyve-lab CLI
        v
group-restricted control.sock
        |
        v
   bhyve-labd (root)
      |      |       |        |
      |      |       |        +-- file/ZFS templates, disks, dumps
      |      |       +----------- bridge/tap networking
      |      +------------------- guest preparation and savecore/kgdb
      +-------------------------- process and resource lifecycle
        |
        +-- bhyve-lab-supervise -- bhyve
        |
        +-- bhyve-lab-console -- /dev/nmdmNB
                    |
                    +-- append-only serial.log
                    +-- group-restricted console.sock

Client-side only:
  bhyve-lab vm ssh/push/pull -- ssh/scp -- host-only guest address
```

The Codex skill explains how to use this system. It does not confer privilege
or enforce policy.

## 2. Trust boundaries

### 2.1 Trusted lab group

The configured `socket_group`, normally `bhyvelab`, can request VM lifecycle,
kernel injection, crash collection, and destruction of disposable lab
resources. This is a privileged operational role even though the CLI itself
runs without root.

### 2.2 Privileged controller

`bhyve-labd` is the security and consistency boundary. It validates typed
requests and is the only component permitted to invoke privileged host tools
for:

- bhyve lifecycle control;
- file image allocation/copying and ZFS creation, cloning, snapshots, and destruction;
- bridge and tap configuration;
- offline UFS guest modification;
- dump extraction and kgdb analysis;
- helper and supervisor process management.

The controller accepts no arbitrary command string. It builds every executable
and argument vector internally.

### 2.3 Guest boundary

Guests run test kernels and must be considered untrusted. Their network is a
private, host-only subnet by default. SSH host-key persistence is disabled by
the convenience client because disposable guests reuse deterministic
addresses; these SSH helpers must not be used for machines outside the lab.

### 2.4 Client credential boundary

The daemon reads and injects an SSH public key. The corresponding private key
is used only by the unprivileged `bhyve-lab` client when it starts `ssh` or
`scp`. Private key material never crosses the controller socket.

## 3. Components

### 3.1 `bhyve-lab`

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

### 3.2 `bhyve-labd`

The root daemon:

- loads and validates configuration;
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
partially written manifests.

### 3.3 `bhyve-lab-supervise`

The supervisor launches bhyve and writes a durable exit record. The controller
records and verifies the supervisor PID rather than trusting an arbitrary PID.
This lets it distinguish a live owned VM from stale state or PID reuse.

FreeBSD may report the executable path as `-` if the installed supervisor was
replaced while an older process remained active. In that case the controller
also validates the exact supervisor command name.

### 3.4 `bhyve-lab-console`

The console broker is the sole owner of `/dev/nmdmNB`; bhyve owns the matching
`/dev/nmdmNA`. The broker configures its endpoint in raw/no-echo mode before
forwarding data.

It performs two functions concurrently:

- Every guest byte is appended to `serial.log`.
- At most one interactive client receives output and may submit input through
  `console.sock`.

Additional interactive connections are rejected. This prevents competing
readers from splitting panic output and prevents tty echo feedback loops.

### 3.5 Codex skill

The installed `bhyve-lab` skill contains the safe crash workflow, command
reference, triage order, and escalation rules. It directs Codex to use the
structured client rather than direct bhyve, ZFS, mount, mdconfig, bhyvectl, or
savecore commands.

## 4. Storage model

Storage operations are centralized in `internal/controller/storage.go`.
`storage_backend` selects `zfs` (the compatible default) or `file`. New VM and
template records identify their backend; absent backend fields in schema-v1
records mean ZFS. Exact resource validation rejects backend or root mismatches
rather than reinterpreting existing state.

With `storage_backend = "file"`, storage on UFS is:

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

Guest preparation temporarily attaches a raw image as a vnode-backed md device,
then uses the same GPT/UFS preparation code as ZFS. `mdconfig -l -v` discovers
attachments by backing filename rather than trusting saved unit numbers. Retry
recovers only mounts at the VM's expected mountpoint, and detach never uses
force. bhyve opens the raw image files after preparation detaches them.

File collection durably copies the stopped VM's dump into the artifact
directory's `raw/dump.raw`. It extracts from that copy through a temporary read-only md
device and clears the original only after successful extraction, verification,
and extraction-device cleanup. `collection.json` identifies the preserved copy.
VM destruction retains collected artifacts. Same-second retries use fixed-width
numeric suffixes (`VM-TIMESTAMP-000001`); artifact lookup matches the exact VM
name and orders timestamp and retry fields numerically.

Assuming the default ZFS root, a VM uses:

```text
zroot/bhyve-lab-go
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
can therefore target one validated VM container.

Controller files use the configured roots:

```text
/var/db/bhyve-lab-go/
├── templates/*.json
├── symbols/*.json
├── symbol-files/SYMBOL_SET/...
├── vms/*.json
└── artifacts/VM-TIMESTAMP/

/var/run/bhyve-lab-go/
├── control.sock
└── vms/VM/
    ├── bhyve-argv.json
    ├── bhyve.pid
    ├── bhyve.log
    ├── console.pid
    ├── console.sock
    ├── console-broker.log
    ├── serial.log
    └── exit.json
```

An artifact directory contains the extracted `vmcore.N`, savecore output such
as `info.N`, copied run evidence, `collection.json`, `kgdb.txt`, and
`analysis.json` as available.

## 5. Resource allocation

VM names are validated lowercase identifiers. From existing durable VM state,
the controller assigns the first free:

- nmdm unit;
- tap interface number, skipping any tap that already exists on the host;
- deterministic address beginning at host 10 in `lab_cidr`.

The controller validates that derived datasets remain below `zfs_root`, that
interface and PCI identifiers contain only accepted syntax, and that debug
ports are unprivileged.

## 6. Guest preparation

Before every start, the controller prepares the stopped guest offline:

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
Unknown partition layouts are rejected.

## 7. VM startup sequence

Startup proceeds in this order:

1. Confirm the VM is not already running.
2. Prepare the guest offline.
3. Create or reuse the private bridge and tap interface. A tap the lab creates
   carries the description `bhyve-lab:<vm>`. An existing tap is reused only
   if it carries that VM's description, or has no description and is already
   a member of the lab bridge, as taps from earlier releases are; otherwise
   the start is refused. Destroy removes a tap only under the same rule.
4. Add the tap to the bridge only if it is not already a member.
5. Start the console broker and wait for its Unix socket.
6. Start the detached bhyve supervisor.
7. Wait for and validate the supervisor PID.
8. Atomically record the running VM state.

Detached helpers use `daemon -f` so inherited controller-client descriptors
are closed. A helper cannot keep an RPC connection open accidentally.

## 8. Hybrid control flow

### 8.1 Healthy guest

Routine work uses SSH:

```text
client -> control.sock -> validated running VM/address
client -> ssh/scp -> guest vtnet0
```

This is suitable for copying modules, loading a driver, gathering live state,
and running tests. Deployment does not imply that a panic is expected.

### 8.2 Panic and recovery

Serial remains independent of guest networking:

```text
guest kernel -> COM1 -> nmdm A/B -> console broker -> serial.log
                                             |
                                             +-> console client
```

When the kernel panics, SSH may terminate immediately, but the broker continues
capturing panic text, dump progress, DDB interaction, and reboot messages.
An example watcher polls durable state and bounded broker logs. It emits a
terminal notification and debugging guidance without automatically collecting,
rebooting, or otherwise resolving the operator's DDB/GDB-versus-dump choice.

## 9. Crash collection and analysis

The dedicated dump disk (raw file or ZVOL) is attached to the guest as `vtbd1`. The configured guest writes
its kernel dump there.

Collection requires a stopped VM. It snapshots the dump dataset (or copies the
raw dump file) before
calling `savecore -k`, which preserves the original dump header. It requires
nonempty `vmcore.*` and `info.*` files, then clears the live dump header with
`savecore -c`. A failed extraction, verification, or clear leaves the VM out
of the collected phase, while the pre-extraction snapshot or raw copy preserves evidence.
The artifact metadata records all three outcomes.

Analysis locates the newest matching artifact directory, the extracted
`vmcore`, and the registered `kernel.debug`. kgdb receives a fixed command
script over standard input to report:

- `panicstr`;
- all threads;
- full backtraces for all threads.

The analysis manifest records the VM, kernel, core, report, and timestamp.
When `--module` is supplied, the controller validates the `.ko` and sibling
`.ko.debug` against the import allowlist, hashes and copies both into a
content-addressed artifact subdirectory, records both origins and hashes, and
places `add-kld` commands before all kgdb inspection commands.

## 10. Lifecycle and cleanup invariants

- Running status requires a live, identity-verified supervisor.
- A live supervisor PID file can repair stale durable phase state.
- A stopped process causes status to record its exit status and stop the
  console broker.
- Graceful stop signals only the verified supervisor.
- Forced stop uses the scoped bhyvectl operation for the named VM.
- Destroy refuses a running VM.
- Destroy stops the console broker before removing the VM's validated storage
  directory or ZFS container and runtime state.
- Non-disposable destruction requires explicit confirmation.
- Run cleanup applies disposable ownership rules and should follow verified
  collection or explicit evidence-discard authorization.

## 11. Extension points

An MCP server, if later required, should translate MCP tools into the same
typed controller protocol. It must not reimplement privileged validation.

Other possible extensions include ZFS-root guests, NAT, DHCP, installer
orchestration, richer artifact schemas, serial replay, and automated panic
classification. Each must preserve the existing trust boundary and evidence
retention rules.

## Go implementation contracts

All socket requests and responses require `version: 1`. Durable JSON objects
require `schema_version: 1`. Missing or unsupported versions are rejected
without modifying the stored state.
`bhyve-argv.json` is a versioned object containing an `args` array.

Configuration is TOML with unknown fields rejected. `helper_root` selects the
installed helper directory and defaults to `/usr/local/libexec`. An omitted
`artifact_root` is derived from `state_root`. Native statistics use cgo and the
host libvmmapi header. A process-wide lock serializes access to its internal
buffers, which are copied inside C before returning to Go.

The console uses a bounded per-client queue. Overflow or a write timeout detaches
a slow reader while serial capture continues. Guest writes use `os.Root` to
confine symlink resolution to the mounted guest filesystem.

Fresh namespaces can be initialized with `host init --confirm`; only the
administrator-configured storage root can be created. Reset requests cause bhyve
to exit with reboot status 0; start the stopped VM explicitly afterward.
Destroy also releases a remaining kernel VMM object before removing disks
and ownership state. Runtime directories preserve lab-group console access
while temporary guest mount directories remain private.
