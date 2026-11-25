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
 "analyzers": ["crash"], "gdb_stub": true, "tpm": ["swtpm"],
 "architectures": {"amd64": "hardware"}}
```

`tpm` lists the TPM types VMs can be created with: `["swtpm"]` when swtpm is
installed, otherwise empty. The `tpm:swtpm` check reports its version.

## Register inputs

The controller accepts imports only below `allowed_import_roots`.

FreeBSD guests (the default `--guest-os freebsd`):

```text
vmlab --json template import NAME /approved/path/disk.raw
vmlab --json symbols register NAME /usr/obj/.../sys/KERNEL --kind host-build
vmlab --json symbols register NAME /approved/path/bundle --kind bundle
```

Add `--arch arm64` to `template import` for a FreeBSD/arm64 image;
`symbols register` reads the architecture from the kernel.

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
vmlab --json vm create NAME --template TEMPLATE --symbols SYMBOLS \
  --disposable --tpm swtpm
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
  `signal`, `suspend`, `tpm-exited` or `error`, plus the raw `exit_status`;
- `tpm_device`: for a VM with a TPM, its state directory, socket, log, swtpm
  PID and `exited` flag;
- `address`: the guest's host-only IPv4 address.

`--kernel-args` takes space-separated words of letters, digits and `_.,:=/+@-`.
It applies to Linux guests only.

`--share-9p` creates a private host directory under the controller state root
and exposes it to that VM as `labshare`:

- FreeBSD 15 guests: load `p9fs` and `virtio_p9fs`, then
  `mount -t p9fs labshare /mnt`.
- Linux guests: `mount -t 9p -o trans=virtio,version=9p2000.L labshare /mnt`.

The share and guest disk persist through stops and starts.

`--guest-debug` (FreeBSD only) also installs the symbol set's `.debug` files
in the guest's `/boot/kernel`. Leave it off: `run analyze` reads them on the
host. Use it only for a debugger running inside the guest.

### TPM

`--tpm swtpm` gives the VM a TPM 2.0 backed by swtpm, a software TPM; use it
only when `host doctor` lists `swtpm` under `capabilities.tpm`. A template can
make it the default (`template import ... --tpm swtpm`); `--tpm none` declines
that default for one VM. The choice is fixed at creation.

- The guest sees a TPM 2.0 CRB device with an ACPI `TPM2` table, as
  `/dev/tpm0`. A FreeBSD guest needs `device tpm` in its kernel (amd64
  `GENERIC` on 15 has it) or `tpm_load="YES"` in `/boot/loader.conf`, and
  `security/tpm2-tools` in the template or installed through the proxy;
  a Linux guest needs `CONFIG_TCG_CRB` and `tpm2-tools`. Check with
  `vm ssh NAME -- tpm2_getrandom 8`.
- The TPM's state (endorsement key, NV indexes, owner hierarchy) persists
  across starts, stops and guest reboots until `vm destroy`. Every VM starts
  with its own empty state; none is copied from a template.
- PCRs reset at every boot: each hypervisor run gets a new swtpm process.
- `vm status` reports `tpm_device` (state directory, socket, log, swtpm PID,
  `exited`). `vm logs` includes the swtpm log as `tpm`. `run collect` copies
  that log as `swtpm.log`, but never the state, which holds the VM's keys.
- `exit_reason: "tpm-exited"` means swtpm didn't start, or ended while the
  guest ran; read the `tpm` log.

```text
vmlab --json vm tpm reset NAME [--confirm]
```

`vm tpm reset` returns a stopped VM's TPM to its manufactured state: a new
endorsement key and empty NV storage at the next start. It discards the TPM's
identity, so a non-disposable VM needs `--confirm` and the user's approval.
The host's own TPM is never available to guests.

Each `vm start` installs the registered kernel:

- FreeBSD guests on bhyve: the files are copied into the guest's
  `/boot/kernel`, overwriting same-named files there.
- Every other combination: the kernel goes on a seed and payload disk that the
  guest applies at boot. A FreeBSD guest on QEMU reboots once when its kernel
  changes. A Linux guest on QEMU boots the symbol set's `bzImage` directly.

Before mounting a FreeBSD guest's root, `vm start` runs `fsck_ffs -p` on it;
`vm logs` shows the output as `fsck`. If the file system is damaged beyond
that, the start fails and nothing is mounted. `vm start NAME --repair` runs
`fsck_ffs -y`, which can remove damaged files: ask the user first, especially
when the test concerns file systems.

`vm stop` asks for an ACPI poweroff: SIGTERM to bhyve, or QMP
`system_powerdown` on QEMU. Request an orderly shutdown inside the guest when
preserving guest data.

Destroying a stopped VM removes its file-backed or ZFS system and dump disks,
its seed disks, firmware variables, TPM state, runtime logs, and the share
and all its contents. See the
[user guide](../../../docs/03-user-guide.md#81-what-persists-through-the-lifecycle).

Non-disposable destruction requires `--confirm`. `vm stop --force`, `vm reset`,
PCI passthrough, and `--gdb-port PORT` are exceptional debugging controls.

`vm console NAME` attaches to the controller-managed serial broker. Press
Ctrl-] to detach. The broker remains the sole owner of the guest serial port,
logs all output, and allows only one interactive writer.

Use the host-only SSH channel for commands and file transfer while the guest
is responsive:

```text
vmlab --json vm wait NAME [--ssh] [--timeout SECONDS]
vmlab vm ssh NAME [-i PRIVATE_KEY] -- COMMAND [ARG ...]
vmlab vm push NAME LOCAL_PATH REMOTE_PATH [-i PRIVATE_KEY] [-r]
vmlab vm pull NAME REMOTE_PATH LOCAL_PATH [-i PRIVATE_KEY] [-r]
```

These commands require `ssh_authorized_key` in the daemon configuration. They
run `ssh` or `scp` as the unprivileged client and never give the private key to
the controller. Without `-i`, the key is `VMLAB_IDENTITY`, then `identity` in
`~/.config/vmlab/client.toml`.

Use `vm wait NAME --ssh` after a start instead of a polling loop. It succeeds
when the guest runs a command (on the symbol set's kernel release, if it records
one) and fails at once, with the reason, when the VM stops or panics.
`--connect-timeout SECONDS` and `--ssh-option KEY=VALUE` tune all four commands.

## Crash workflow

```text
vmlab --json run start NAME --template TEMPLATE --symbols SYMBOLS \
  [--dump-method METHOD] [--kernel-args ARGS] [--guest-debug] [--tpm swtpm]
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
