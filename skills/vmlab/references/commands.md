# Command Reference

## Host and inventory

For a fresh installation, `vmlab host init --confirm` creates only the
administrator-configured storage root (file directory or ZFS dataset). Require
`host doctor` to pass afterward before importing inputs or starting VMs.

```text
vmlab --json host doctor
vmlab --json template list
vmlab --json symbols list
vmlab --json vm list
```

`vm list` returns every VM record, each refreshed like `vm status`, so
`phase` and `pid` reflect the hypervisor process.

`host doctor` returns `data.checks` (name, ok, detail) and
`data.capabilities`:

```json
{"hypervisor": "qemu", "host_os": "linux", "storage": "file",
 "guest_os": ["freebsd", "linux"],
 "dump_methods": ["dump-disk", "guest-memory", "kdump"],
 "analyzers": ["crash"], "gdb_stub": true}
```

## Register inputs

The controller accepts imports only below `allowed_import_roots`.

FreeBSD guests (the default `--guest-os freebsd`):

```text
vmlab --json template import NAME /approved/path/disk.raw
vmlab --json symbols register NAME /usr/obj/.../sys/KERNEL --kind host-build
vmlab --json symbols register NAME /approved/path/bundle --kind bundle
```

A FreeBSD symbol source must contain `kernel`, `kernel.debug`, and any
required `*.ko`/`*.ko.debug` pairs.

Linux guests:

```text
vmlab --json template import NAME /approved/path/cloud.raw \
  --guest-os linux --root-device /dev/vda1
vmlab --json symbols register NAME /approved/path/linux-build \
  --guest-os linux --kind host-build
vmlab --json symbols register NAME /approved/path/bundle \
  --guest-os linux --kind bundle
```

A Linux `host-build` is a kernel build tree after
`make modules_install INSTALL_MOD_PATH=$PWD`. It needs `arch/x86/boot/bzImage`
and `vmlinux`; `System.map`, `.config` and `lib/modules/RELEASE` are copied
when present. A Linux `bundle` holds `bzImage` (or `vmlinuz`) and `vmlinux`
at its top level, with optional `System.map`, `config`, `initrd`, `release`
and `lib/modules`. Files are copied into controller storage and hashed; the
record shows `release`.

## VM lifecycle

```text
vmlab --json vm create NAME --template TEMPLATE --symbols SYMBOLS --disposable
vmlab --json vm create NAME --template TEMPLATE --symbols SYMBOLS \
  --disposable --share-9p
vmlab --json vm create NAME --template LINUX --symbols LINUX_SYMBOLS \
  --disposable --kernel-args "oops=panic nokaslr" --dump-method kdump
vmlab --json vm start NAME
vmlab --json vm status NAME
vmlab --json vm stats NAME
vmlab --json vm logs NAME --lines 200
vmlab --json vm stop NAME
vmlab --json vm destroy NAME
```

The fields of `vm status` that matter most are:

- `phase`: `created`, `running`, `stopped` or `collected`;
- `guest_os`, `hypervisor` and `dump_method`;
- `guest_state`: QEMU only, such as `running` or `guest-panicked`;
- `exit_reason`: `poweroff`, `reboot`, `halt`, `crash`, `panic`, `forced`,
  `signal`, `suspend` or `error`, plus the raw `exit_status`;
- `address`: the guest's host-only IPv4 address.

`--kernel-args` takes space-separated words of letters, digits and `_.,:=/+@-`.
It applies to Linux guests only.

`--share-9p` creates a private host directory under the controller state root
and exposes it to that VM as `labshare`:

- FreeBSD 15 guests: load `p9fs` and `virtio_p9fs`, then
  `mount -t p9fs labshare /mnt`.
- Linux guests: `mount -t 9p -o trans=virtio,version=9p2000.L labshare /mnt`.

The share and guest disk persist through stops and starts.

Each `vm start` installs the registered kernel:

- FreeBSD guests on bhyve: the files are copied into the guest's
  `/boot/kernel`, overwriting same-named files there.
- Every other combination: the kernel goes on a seed and payload disk that the
  guest applies at boot. A FreeBSD guest on QEMU reboots once when its kernel
  changes. A Linux guest on QEMU boots the symbol set's `bzImage` directly.

`vm stop` asks for an ACPI poweroff: SIGTERM to bhyve, or QMP
`system_powerdown` on QEMU. Request an orderly shutdown inside the guest when
preserving guest data.

Destroying a stopped VM removes its file-backed or ZFS system and dump disks,
its seed disks, firmware variables, runtime logs, and the share and all its
contents. See the
[user guide](../../../docs/03-user-guide.md#81-what-persists-through-the-lifecycle).

Non-disposable destruction requires `--confirm`. `vm stop --force`, `vm reset`,
PCI passthrough, and `--gdb-port PORT` are exceptional debugging controls.

`vm console NAME` attaches to the controller-managed serial broker. Press
Ctrl-] to detach. The broker remains the sole owner of the guest serial port,
logs all output, and allows only one interactive writer.

Use the host-only SSH channel for commands and file transfer while the guest
is responsive:

```text
vmlab vm ssh NAME [-i PRIVATE_KEY] -- COMMAND [ARG ...]
vmlab vm push NAME LOCAL_PATH REMOTE_PATH [-i PRIVATE_KEY] [-r]
vmlab vm pull NAME REMOTE_PATH LOCAL_PATH [-i PRIVATE_KEY] [-r]
```

These commands require `ssh_authorized_key` in the daemon configuration. They
run `ssh` or `scp` as the unprivileged client and never give the private key to
the controller.

`--guest-debug` (FreeBSD only) also installs the symbol set's `.debug` files
in the guest's `/boot/kernel`. Leave it off: `run analyze` reads them on the
host. Use it only for a debugger running inside the guest.

## Crash workflow

```text
vmlab --json run start NAME --template TEMPLATE --symbols SYMBOLS \
  [--dump-method METHOD] [--kernel-args ARGS] [--guest-debug]
vmlab --json run status NAME
vmlab --json run collect NAME
vmlab --json run analyze NAME [--module /approved/path/driver.ko]...
vmlab --json run clean NAME
```

Keep deployment and testing separate from recovery. Monitor `run status` and
bounded `vm logs` output in another process. When a panic appears
(`panic:` on FreeBSD, `Kernel panic` or `Oops` on Linux), notify the user and
do not automatically reboot or collect: the user may need `vm console` or an
already configured loopback GDB endpoint.

When to collect depends on the dump method:

| Method | Collect when | What `run collect` does |
|--------|--------------|-------------------------|
| `dump-disk` | serial shows `Dump complete` and the VM has stopped | Snapshots or copies the dump disk, extracts `vmcore.N` and `info.N` (savecore on FreeBSD hosts, the built-in reader on Linux hosts), verifies them, then clears the dump header |
| `guest-memory` | the VM is still running, normally with `guest_state: "guest-panicked"` | Writes the guest's memory as `vmcore.kdump` over QMP, verifies it, then force-stops the VM |
| `kdump` | the capture kernel has saved the vmcore and the VM has stopped (it reboots after saving, which ends the VM) | Copies the dump disk, mounts its ext4 file system read-only, copies the newest `/var/crash` directory written since the VM started into `kdump/`, and reassembles a flattened `dump.STAMP` into `dump.STAMP.kdump` |

`run analyze` uses the recorded symbol manifest:

- FreeBSD guests: `kgdb` with `kernel.debug`, producing `kgdb.txt`. Each
  `--module` `.ko` needs a sibling `.ko.debug`.
- Linux guests: `crash` with `vmlinux`, producing `crash.txt`. It loads the
  symbol set's `lib/modules` unless explicit `--module` files are given; a
  sibling `.ko.debug` is optional.

The controller copies and hashes every module before loading it. Each run
also writes `analysis.json` with `analyzer`, `conclusive` and the module
hashes. If the analyzer is not installed on the host, `run analyze` fails
with a message naming the run directory that is ready for offline analysis.

Every response contains `version: 2`, `ok`, `message`, and optional `data`.
Treat `ok=false` as a stopped workflow and surface `message`; do not parse
human text to infer success.
