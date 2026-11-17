# bhyve Lab User Guide

## 1. Scope

This guide installs and operates `bhyve-lab` on a FreeBSD host for disposable
FreeBSD kernel and device-driver testing. It covers the default local,
host-only configuration.

Commands that modify the host require administrator access. Day-to-day lab
commands run as a trusted member of the `bhyvelab` group.

## 2. Host prerequisites

You need:

- An amd64 FreeBSD host with hardware virtualization enabled.
- Free space on UFS (file storage), or a ZFS pool.
- bhyve and the vmm, nmdm, bridge, and tuntap kernel facilities.
- UEFI firmware for bhyve, such as the `edk2-bhyve` package.
- `kgdb` suitable for the guest kernel version.
- Go 1.27.3, a C compiler, FreeBSD headers, and libvmmapi to build this repository.

The current guest importer supports raw FreeBSD UEFI images containing GPT
and a UFS root filesystem.

## 3. Build and install

From the repository root:

```text
make
sudo pw groupadd bhyvelab
sudo pw groupmod bhyvelab -m USER
```

If the group already exists, omit `groupadd`.

Log out completely and log in again after adding the user. Group membership is
fixed when the login session starts; opening another shell in the same session
is insufficient. Confirm it before continuing:

```text
id -Gn
```

Install the binaries and create the default host resources:

```text
sudo make install
sudo install -d -o root -g bhyvelab -m 2770 \
  /var/tmp/bhyve-lab-imports
sudo sysrc kld_list+="vmm nmdm if_bridge"
sudo sysrc bhyve_labd_enable=YES
```

`install -d` creates the import directory if absent, assigns it to the trusted
`bhyvelab` group, and sets mode `2770`. The set-group-ID bit makes staged
module directories inherit that group. It does not copy an image.

FreeBSD GENERIC includes tuntap. For a custom kernel that provides it only as
a module, add the modern module name:

```text
sudo sysrc kld_list+="if_tuntap"
```

Do not add the obsolete `if_tap` name.

## 4. Configure the controller

Edit `/usr/local/etc/bhyve-lab.toml`. The installed example contains:

```toml
helper_root = "/usr/local/libexec"
socket_path = "/var/run/bhyve-lab-go/control.sock"
state_root = "/var/db/bhyve-lab-go"
artifact_root = "/var/db/bhyve-lab-go/artifacts"
storage_backend = "zfs"
zfs_root = "zroot/bhyve-lab-go"
bridge = "bridge99"
lab_cidr = "192.0.2.0/24"
firmware = "/usr/local/share/edk2-bhyve/BHYVE_UEFI_CODE.fd"
dump_size = "4G"
default_memory = "2G"
default_cpus = 2
socket_group = "bhyvelab"
allowed_import_roots = ["/usr/obj", "/var/tmp/bhyve-lab-imports"]
allowed_passthrough = []
allowed_uplinks = []
dry_run = false
```

### Storage on an existing UFS filesystem

To use this host's existing UFS disk, set:

```toml
storage_backend = "file"
storage_root = "/var/db/bhyve-lab-go/storage"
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

`mdconfig` temporarily exposes images as block devices for guest preparation
and collection. These devices are detached before bhyve opens the raw files.
Interrupted preparation is recovered using the actual backing-file mapping;
a foreign mount or failed unmount/detach blocks reuse instead of forcing it.
GENERIC provides md support; `mdconfig` can load `geom_md` when needed.
No persistent `mdconfig_*` entries in `/etc/rc.conf` are required.

Keep the host module/service settings from section 3. The controller creates its
host-only bridge and tap interfaces, so no `cloned_interfaces`, static bridge/tap,
forwarding, or NAT settings are needed in `/etc/rc.conf` for this configuration.
Enabling the service starts the controller; VMs are still started explicitly.

The default backend remains ZFS. Existing records without a backend field mean
ZFS, and changing the configured backend does not migrate them. Use separate
state and storage roots for a new backend inventory, and import templates again.
`host init --confirm` initializes the selected storage namespace; `host doctor`
checks that backend without requiring ZFS for file storage.

### 4.1 Configure hybrid SSH access

Create a dedicated key rather than reusing a personal login key:

```text
ssh-keygen -t ed25519 -f /home/USER/.ssh/bhyve-lab -N ''
```

Add the public-key path to the daemon configuration:

```toml
ssh_authorized_key = "/home/USER/.ssh/bhyve-lab.pub"
```

The daemon injects only this public key. The client uses the private key
directly and does not send it through the privileged controller.

Start or restart the service:

```text
sudo service bhyve_labd start
bhyve-lab host init --confirm
```

After later configuration changes, use:

```text
sudo service bhyve_labd restart
```

## 5. Verify the host

Run the human-readable readiness report:

```text
bhyve-lab host doctor
```

For automation:

```text
bhyve-lab --json host doctor
```

Every check must pass before starting a run. `host doctor` recognizes kernel
facilities that are either built in or dynamically loaded.

If the client reports `Permission denied`, confirm:

- the user logged out and back in after joining `bhyvelab`;
- `id -Gn` includes `bhyvelab`;
- the service is running;
- `/var/run/bhyve-lab-go/control.sock` belongs to the configured group.

## 6. Prepare a FreeBSD template

Place a raw image below an allowed import root. For example:

```text
sudo install -o root -g bhyvelab -m 0640 \
  FreeBSD-15.1-STABLE-amd64-ufs.raw \
  /var/tmp/bhyve-lab-imports/FreeBSD-15.1-STABLE-amd64-ufs.raw
```

Verify upstream checksums and compression before importing. Import the image:

```text
bhyve-lab template import freebsd-15-ufs \
  /var/tmp/bhyve-lab-imports/FreeBSD-15.1-STABLE-amd64-ufs.raw
```

List registered templates:

```text
bhyve-lab template list
```

Remove a template only when no required runs depend on it:

```text
bhyve-lab template remove freebsd-15-ufs --confirm
```

## 7. Register a matching kernel build

Register a FreeBSD kernel build under an allowed root such as `/usr/obj`:

```text
bhyve-lab symbols register generic-15 \
  /usr/obj/usr/src/amd64.amd64/sys/GENERIC \
  --kind host-build
```

For a prepared imported bundle, use `--kind bundle`. The source must contain
`kernel`, `kernel.debug`, and required `.ko`/`.ko.debug` artifacts.

List registered symbol sets:

```text
bhyve-lab symbols list
```

Keep the manifest hash from JSON output with test results. It is the identity
used to match a dump to its debugging symbols.

## 8. Create and operate a VM

For a reusable lifecycle managed explicitly:

```text
bhyve-lab vm create test-1 \
  --template freebsd-15-ufs \
  --symbols generic-15 \
  --disposable
bhyve-lab vm start test-1
bhyve-lab vm status test-1
bhyve-lab --json vm stats test-1
```

`vm stats` reads cumulative, per-vCPU kernel counters through libvmmapi for
an owned, running VM. Each counter includes its index, kernel description, and
value. Take snapshots before and after a workload and subtract values with
matching vCPU IDs and indices to isolate that workload's activity.

Optional create settings include `--memory`, `--cpus`, `--gdb-port`, and an
administrator-allowlisted `--passthrough` selector.

### 8.1 What persists through the lifecycle

| Action | What happens to the VM's files |
| --- | --- |
| `vm create` | Creates a writable template copy (file backend) or ZFS clone and a separate dump disk. With `--share-9p`, also creates a private host directory under `state_root/shares/NAME`. The template and registered symbol set remain separate. |
| `vm start` | Mounts the stopped guest's UFS root on the host, updates managed network, SSH, and dump settings, and copies **every file in the registered symbol set** into guest `/boot/kernel` by filename. Existing files with those names are overwritten on **every start**. It then launches bhyve. Other guest disk changes and 9P share contents persist. |
| Guest shutdown or `vm stop` | Ends the running VM. The system disk, dump disk, and 9P share remain for the next start. `vm status` also records a VM that exited on its own as stopped. |
| `vm destroy` | Requires a stopped VM. Removes its owned file-storage directory or ZFS dataset, including system and dump disks; removes its runtime logs and metadata; and, if enabled, recursively removes the private 9P share **and all its contents**. The template, registered symbol set, and separately collected artifacts remain. |

`--disposable` allows `vm destroy` without `--confirm`; it does not schedule
automatic cleanup. A non-disposable VM needs `vm destroy NAME --confirm`.
Destroy a VM only after pulling any files needed from its guest disk or 9P
share and saving any runtime logs needed for analysis. `run clean NAME` has
the same destruction behavior for a disposable VM created with `run start`.

The kernel and module copies come from the stored symbol set created by
`symbols register`, not from a live build directory. A kernel or module placed
only in guest `/boot/kernel` under a filename present in that set will be
replaced at the next `vm start`. To make such a change persistent, register
the desired build as a new symbol set and create a VM with it, or install an
experimental module under a separate path such as `/boot/modules` and load it
explicitly. `vm start` does not reset the entire guest disk to the template.

### 8.2 Stop and remove a VM

For an orderly shutdown, request it inside the guest, then check `vm status`
until it reports `stopped`:

```text
bhyve-lab vm ssh test-1 -- shutdown -p now
bhyve-lab vm status test-1
```

`vm stop` sends SIGTERM to the bhyve supervisor, which forwards it to bhyve.
It does not request an orderly guest shutdown. Use it when an immediate stop
is acceptable:

```text
bhyve-lab vm stop test-1
```

If the guest is hung and the test requires forced poweroff:

```text
bhyve-lab vm stop test-1 --force
```

Destroy a stopped disposable VM:

```text
bhyve-lab vm destroy test-1
```

## 9. Use the hybrid access channels

### 9.1 SSH for normal work

Wait until the guest has finished first-boot SSH host-key generation. Then run
a command:

```text
bhyve-lab vm ssh test-1 \
  -i /home/USER/.ssh/bhyve-lab -- uname -a
```

Copy a module into the guest:

```text
bhyve-lab vm push test-1 ./if_example.ko /tmp/if_example.ko \
  -i /home/USER/.ssh/bhyve-lab
```

Copy results back:

```text
bhyve-lab vm pull test-1 /tmp/test-results.txt ./test-results.txt \
  -i /home/USER/.ssh/bhyve-lab
```

Use `-r` with `push` or `pull` for directories.

These helpers disable persistent host-key storage because disposable VMs can
reuse private lab addresses with new host keys. Do not use them for non-lab
systems. They also use bounded connection and server-alive timeouts so an SSH
process terminates after a guest panic instead of waiting indefinitely.

### 9.2 Serial for panic capture and recovery

Read bounded serial, broker, and bhyve logs:

```text
bhyve-lab vm logs test-1 --lines 200
```

Attach interactively only when boot recovery or DDB input is needed:

```text
bhyve-lab vm console test-1
```

Press Ctrl-] to detach. Do not open `/dev/nmdm*` directly. The broker must
remain the only nmdm reader so serial bytes are captured exactly once.

## 10. Run a controlled panic test

Create and start a disposable run in one operation:

```text
bhyve-lab run start panic-1 \
  --template freebsd-15-ufs \
  --symbols generic-15
```

Confirm the dump device and debugger policy over SSH:

```text
bhyve-lab vm ssh panic-1 -i /home/USER/.ssh/bhyve-lab -- \
  /sbin/dumpon -l
bhyve-lab vm ssh panic-1 -i /home/USER/.ssh/bhyve-lab -- \
  /sbin/sysctl debug.debugger_on_panic
```

The expected dump device is `vtbd1`. Attach the serial console in another
terminal if interactive observation is required:

```text
bhyve-lab vm console panic-1
```

Trigger the controlled panic through SSH:

```text
bhyve-lab vm ssh panic-1 -i /home/USER/.ssh/bhyve-lab -- \
  /sbin/sysctl debug.kdb.panic=1
```

The SSH session will normally disconnect. Serial should show
`panic: kdb_sysctl_panic`, a backtrace, dump progress, and `Dump complete`.
Depending on guest kernel policy, it may enter DDB or automatically reboot.

If DDB appears, use its `dump` command to write the configured dump and
`reset` or `reboot` only after the dump completes.

## 11. Collect, reboot, and analyze

Check status until the VM is stopped:

```text
bhyve-lab run status panic-1
```

Collect before restarting or reusing the dump device:

```text
bhyve-lab run collect panic-1
```

The command returns an artifact directory. Confirm that `collection.json`
contains `"savecore_ok": true`, `"verified": true`, and `"clear_ok": true`.
The controller verifies nonempty `vmcore.*` and `info.*` files before clearing
the dump header. Its pre-`savecore` ZFS snapshot or file-backend
`raw/dump.raw` copy remains preserved. `collection.json` records the
`dump_snapshot` or `dump_copy` location.

Restart the VM and verify it is reachable:

```text
bhyve-lab vm start panic-1
bhyve-lab vm ssh panic-1 -i /home/USER/.ssh/bhyve-lab -- uname -a
```

Analyze the preserved core:

```text
bhyve-lab run analyze panic-1
```

For a separately built driver, pass its loadable module. A sibling
`MODULE.ko.debug` file is required:

```text
bhyve-lab run analyze panic-1 \
  --module /var/tmp/bhyve-lab-imports/BUILD_SHA/MODULE.ko
```

The controller accepts the pair only from an allowed import root, hashes and
copies it into the run artifact, and issues `add-kld` before requesting the
panic string and backtraces.

Review `kgdb.txt` in the returned artifact directory. Triage in this order:

1. Panic string.
2. Current or faulting thread.
3. First useful frame above panic and trap machinery.
4. Driver-owned frames.
5. Other interrupt, taskqueue, teardown, or lock-related threads.
6. Symbol warnings or corrupt frames that make the result inconclusive.

Clean a disposable run only after verifying the artifacts or deciding they
are no longer needed:

```text
bhyve-lab run clean panic-1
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
commands, defaults, and evidence-retention behavior.

## 12. JSON automation

Place `--json` before or after subcommands because it is a global option:

```text
bhyve-lab --json run status panic-1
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
`make install` depends on that build target, then installs the binaries and
service files.

### `host doctor` still prints JSON

Run it without the global flag:

```text
bhyve-lab host doctor
```

`bhyve-lab --json host doctor` deliberately emits JSON.

### A kernel module does not appear loaded

`host doctor` checks the module registry with `kldstat -v`, so a facility may
pass even when no separate `.ko` is loaded because it is built into the
kernel. For tuntap, use `if_tuntap` only on custom modular kernels.

### SSH says connection refused

The guest may still be booting or generating first-boot host keys. Inspect:

```text
bhyve-lab vm logs VM --lines 100
```

Retry after serial reports `Starting sshd`.

### SSH says permission denied

Confirm the daemon configuration points to the expected public key, restart
the daemon, and restart the VM so offline preparation can inject the key and
key-only root SSH policy. Pass the matching private key with `-i`.

### Console output is garbled or duplicated

Do not run `cu` or another reader against `/dev/nmdmNB`. Stop the VM and ensure
only `bhyve-lab` owns its console. The controller's broker configures nmdm in
raw/no-echo mode and must be the exclusive endpoint owner.

### VM restart reports existing bridge membership

Current versions detect existing membership and reuse it. If this occurs with
an older installed binary, rebuild, run `sudo make install`, and restart
`bhyve_labd`.

### Collection fails

Do not restart, clean, or reuse the dump device. Preserve `vm logs` output and
the reported artifact directory. Collection preserves a ZFS snapshot or a full
raw file copy before savecore. A failure while making the copy retains the
original dump and does not clear it. Retrying creates a separate artifact
directory, including when both attempts occur in the same second.

### kgdb reports missing symbols or an unreadable core

Treat the analysis as inconclusive. Verify that the run's recorded symbol
manifest belongs to the installed guest kernel and retain the raw artifacts.

## 14. Operational boundaries

The current release supports local amd64 UEFI FreeBSD GPT/UFS guests, file copies or ZFS
clones, host-only networking, SSH/SCP, brokered nmdm serial, dedicated raw dump
disks, and batch kgdb reports.

It does not configure NAT, DHCP, remote controller access, installer ISOs,
ZFS-root guests, or an MCP transport. PCI passthrough requires both an exact
administrator allowlist entry and host boot-time `ppt` reservation.

## 15. Protocol and verification

Socket messages use protocol version 1, and durable records use state schema
version 1. Missing or unsupported versions are rejected. See the
[testing guide](testing.md) for local checks and native acceptance prerequisites.
