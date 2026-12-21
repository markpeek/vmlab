# Command Reference

## Host and inventory

For a fresh installation, `vmlab host init --confirm` creates only the
administrator-configured storage root (file directory or ZFS dataset). Require
`host doctor` to pass afterward before importing inputs or starting VMs.

```text
vmlab --json host doctor
vmlab --json template list
vmlab --json kernel list
vmlab --json vm list
```

`vm list` returns every VM record, each refreshed like `vm status`, so
`phase` and `pid` reflect the hypervisor process.

`host doctor` returns `data.checks` (name, ok, detail) and
`data.capabilities`. A `vm:NAME` check with `warn` names a VM whose next
start moves it to another address or is refused, with the fix:

```json
{"hypervisor": "qemu", "host_os": "linux", "storage": "file",
 "guest_os": ["freebsd", "linux"],
 "dump_methods": ["dump-disk", "guest-memory", "kdump"],
 "analyzers": ["crash"], "gdb_stub": true, "tpm": ["swtpm"],
 "architectures": {"amd64": "hardware"},
 "limits": {"default_cpus": 2, "default_memory": "2G", "max_cpus": 8,
            "max_memory": "16G", "max_running_memory": "48G"}}
```

`limits` holds the defaults and any administrator limits; a limit that is
absent is unset. On bhyve, `vmm_max_cpus` is the host's `hw.vmm.maxcpu`. Size
`--cpus` and `--memory` within them; memory needs a unit of M, G or T.

`tpm` lists the TPM types VMs can be created with: `["swtpm"]` when swtpm is
installed, otherwise empty. The `tpm:swtpm` check reports its version.

## Register inputs

The controller accepts imports only below `allowed_import_roots`.

FreeBSD guests (the default `--guest-os freebsd`):

```text
vmlab --json template import NAME /approved/path/disk.raw
vmlab --json kernel register NAME /usr/obj/.../sys/KERNEL --kind build
vmlab --json kernel register NAME /approved/path/bundle --kind bundle
```

Add `--arch arm64` or `--arch i386` to `template import` for a FreeBSD/arm64
or FreeBSD/i386 image; `kernel register` reads the architecture from the
kernel. i386 VMs need a FreeBSD host, have no TPM or `--gdb`, and won't start
while the host has `hw.splitlock_force=1`; ask the user to change it.

To build a FreeBSD template from source, follow the bricoler recipe in user guide
section 6. Only when the user asks for it: the first build takes about 45
minutes and uses tens of gigabytes. Use only bricoler's `freebsd-vm-image` task,
and always pass `--freebsd-src-git-checkout/url=` set to the user's tree. Its
other tasks, such as `freebsd-vm-boot` and the test suites, run bhyve or QEMU
outside vmlab. Copy the image into an import root and run `template import`.
Templates are immutable, so give each image a new name.

A FreeBSD kernel source must contain `kernel`, `kernel.debug`, and any
required `*.ko`/`*.ko.debug` pairs. `--modules DIR` (repeatable) adds
out-of-tree modules. `kernel list` shows sizes and users; `kernel remove NAME`
deletes a named kernel no VM uses.

## Iterating on a build

A VM can follow a kernel build tree instead of a named kernel. Use this to
test changes; don't register a kernel or create a VM per build.

```text
vmlab --json vm create NAME --template T --build /usr/obj/.../sys/GENERIC \
  [--modules /path/to/out-of-tree-modules]... --disposable
vmlab --json vm build NAME          # after each kernel build
vmlab --json vm start NAME [--generation N]
vmlab --json vm generations NAME
vmlab --json vm generation pin NAME N KERNEL
vmlab --json vm set-kernel NAME --kernel K | --build DIR [--modules DIR]...
vmlab --json run export NAME
```

- `vm build` takes a new generation if anything changed and makes it the
  VM's current one; it reports `changed` files. It refuses a tree whose
  build is incomplete or in progress: wait for the build to finish. It is the
  only command that reads the tree; `vm start` boots the current generation.
- A start's `booted` field names what booted (`NAME#N`); a collected run
  records it, so `run analyze` uses the crashed kernel even after more builds.
- Out-of-tree modules go to `/boot/modules` (FreeBSD) or
  `/lib/modules/RELEASE/extra` (Linux), and `run analyze` loads their debug
  information without `--module`. Loading them in the guest is the test's job.
- `--generation N` goes back to an earlier build; `generation pin` keeps one
  as a named kernel. Old generations are pruned; runs keep their kernel.
- `run export NAME` copies the latest run's kernel files into the run under
  `kernel/`, so it can be analyzed elsewhere.

Linux guests:

```text
vmlab --json template import NAME /approved/path/cloud.raw \
  --guest-os linux --root-device /dev/vda1
vmlab --json kernel register NAME /approved/path/linux-build \
  --guest-os linux --kind build
vmlab --json kernel register NAME /approved/path/bundle \
  --guest-os linux --kind bundle
```

A Linux `build` is a kernel build tree after
`make modules_install INSTALL_MOD_PATH=$PWD`. It needs `arch/x86/boot/bzImage`
and `vmlinux`; `System.map`, `.config` and `lib/modules/RELEASE` are copied
when present. A Linux `bundle` holds `bzImage` (or `vmlinuz`) and `vmlinux`
at its top level, with optional `System.map`, `config`, `initrd`, `release`
and `lib/modules`. Files are copied into controller storage and hashed; the
record shows `release`.

## VM lifecycle

```text
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL --disposable
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL \
  --disposable --share-9p
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL \
  --disposable --share-9p --hypervisor qemu
vmlab --json vm create NAME --template LINUX --kernel LINUX_KERNEL \
  --disposable --kernel-args "oops=panic nokaslr" --dump-method kdump
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL \
  --disposable --tpm swtpm
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL \
  --disposable --cpus 4 --memory 8G
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL \
  --disposable --disk 8G --disk 8G   # data disks, after user approval
vmlab --json vm set NAME --cpus 4 --memory 8G   # stopped VMs only
vmlab --json vm create NAME --template TEMPLATE --kernel KERNEL \
  --disposable --network lab    # --network outbound only with consent
vmlab --json vm start NAME
vmlab --json vm status NAME
vmlab --json vm stats NAME
vmlab --json vm logs NAME --lines 200
vmlab --json vm stop NAME
vmlab --json vm destroy NAME
```

`vm start`, `vm stop`, `vm reset`, `vm status`, `vm destroy`, `run status`,
`run collect`, `run clean`, `template remove` and `kernel remove` accept
several names and print one JSON response per name, in order. Check `ok` in
each; one failure doesn't stop the others, and the exit status is then 2.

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

The share and guest disk persist through stops and starts. On bhyve the
share is served by bhyve's 9P server (lib9p); with `--hypervisor qemu` it is served
by QEMU's, so the same guest and tests can be tried against both. Unless
the administrator set `emulated_9p = "passthrough"` (shown by
`host doctor`'s `emulation:9p` check), QEMU's server loses group changes
and turns symlinks into regular files; don't count those as client bugs.

`--hypervisor qemu` runs an amd64 guest under QEMU's software emulation on
a host that would run it on bhyve. It needs `allow_emulation`, which
`host doctor` shows as qemu `emulated` in `capabilities.hypervisors`; when it is missing, tell
the user that the administrator must set it, rather than looking for another
way to run QEMU. The VM stays emulated, is much slower, and has no
passthrough, TPM or `vm stats`. Booting takes from 30 seconds to several
minutes, so wait with `vm wait NAME --ssh --timeout 900`. `run test` waits
four times as long for it to answer SSH and to write a dump after a panic;
give the test itself a long `--timeout`, such as `6h`, since a suite that
takes 10 minutes on bhyve can take hours.

To compare a guest's 9P client against both servers, create two VMs from the
same template and kernel, one with `--hypervisor qemu`, run the same test in each,
and compare the reports:

```sh
vmlab --json vm create t-9p-bhyve --template TEMPLATE --kernel KERNEL \
  --disposable --share-9p
vmlab --json vm create t-9p-qemu --template TEMPLATE --kernel KERNEL \
  --disposable --share-9p --hypervisor qemu
vmlab vm start t-9p-bhyve; vmlab vm start t-9p-qemu
vmlab vm wait t-9p-bhyve --ssh; vmlab vm wait t-9p-qemu --ssh --timeout 900
vmlab run test t-9p-bhyve --timeout 2h --result /root/report -- 'SCRIPT'
vmlab run test t-9p-qemu --timeout 8h --result /root/report -- 'SCRIPT'
```

The script mounts the share itself (`mount -t p9fs labshare /mnt`). A
failure on both servers points at the client; one on lib9p only points at
lib9p. A failure on QEMU only is usually QEMU's: its server stores owners
and modes in extended attributes, loses group changes on a FreeBSD host and
stores symlinks as regular files. QEMU's warning in `vm logs` (the
hypervisor section) that the chosen msize is 8192 or less is about
performance, not correctness.

`--guest-debug` (FreeBSD only) also installs the kernel's `.debug` files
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
  changes. A Linux guest on QEMU boots the kernel's `bzImage` directly; for
  an ext2/3/4 root, `vm start` first writes the kernel's modules into it with
  e2fsprogs, so a kernel with a new release boots. `vm logs NAME` shows this
  under `fsck`; "left to the guest at boot" means it didn't, and why.

Before mounting a FreeBSD guest's root, `vm start` runs `fsck_ffs -p` on it,
and before writing a Linux guest's modules, `e2fsck -p`; `vm logs` shows the
output as `fsck`. If the file system is damaged beyond that, the start fails
and nothing is changed. `vm start NAME --repair` runs `fsck_ffs -y` or
`e2fsck -fy`, which can remove damaged files: ask the user first, especially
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

These commands need a key the guest accepts: the public key the VM was created
with, or one in the host's `ssh_authorized_keys`. They run `ssh` or `scp` as
the unprivileged client and never give the private key to the controller.
Without `-i`, the key is `VMLAB_IDENTITY`, then `identity` in
`~/.config/vmlab/client.toml`.

`vm create` and `run start` send the user's public key: `--public-key`, then
`VMLAB_PUBLIC_KEY`, then `public_key` in `client.toml`, then the identity's
`.pub` file. They fail when no key would reach the guest, unless
`--no-ssh-key` is given; a warning on stderr says no public key was found.
Each start rewrites the guest's `authorized_keys` with the current keys, so a
removed key is revoked; a `--no-ssh-key` VM keeps its template's keys while no
key reaches it.

Use `vm wait NAME --ssh` after a start instead of a polling loop. It succeeds
when the guest runs a command (on the kernel's kernel release, if it records
one) and fails at once, with the reason, when the VM stops or panics.
`--connect-timeout SECONDS` and `--ssh-option KEY=VALUE` tune all four commands.

## Crash workflow

```text
vmlab --json run start NAME --template TEMPLATE --kernel KERNEL \
  [--cpus N] [--memory SIZE] [--dump-method METHOD] [--kernel-args ARGS] \
  [--guest-debug] [--tpm swtpm]
vmlab --json run status NAME
vmlab --json run collect NAME
vmlab --json run analyze NAME [--module /approved/path/driver.ko]...
vmlab --json run test NAME [--result GUEST_PATH]... [--output DIR] \
  [--timeout 1h] [--keep-proxy] [--no-collect] [--analyze] -- COMMAND...
vmlab --json run clean NAME          # destroys the VM; runs stay
vmlab --json run list [--orphaned] [--vm NAME] [--older-than 30d]
vmlab --json run remove RUN... --confirm   # after user approval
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

### Test runs

`run test NAME -- COMMAND` runs shell text as root in the guest, detached,
with the proxy variables unset unless `--keep-proxy`. It starts a stopped VM
and waits for SSH first. Results go into a new local directory: `output.log`,
`status`, `results/` (each `--result`), `serial.log` and `summary.json`; with
`--json` the summary is printed too.

| Outcome | Exit | Next step |
|---|---|---|
| `passed` | 0 | read the pulled report |
| `failed` | 1 | read `output.log` and the report |
| (error) | 2 | the message says what failed; a pass with a missing result also exits 2 |
| `panicked` | 3 | a stopped VM was collected (`run`); one still running (DDB, a paused guest-memory VM, a hung guest) is left for the user, as above |
| `rebooted` | 3 | the guest rebooted with no panic on its console, which stopped the VM; nothing collected, output stays in the guest |
| `stopped` | 3 | the VM powered off, halted or was stopped with no panic on its console; nothing collected, output stays in the guest |
| `timeout` | 4 | still running or not answering SSH; the VM is left running |

A kdump guest whose crash kernel isn't loaded gets a warning: a panic
won't leave a dump. `run test` never destroys the VM.

`run analyze` uses the recorded kernel manifest:

- FreeBSD guests: `kgdb` with `kernel.debug`, producing `kgdb.txt`. It
  loads the kernel's own and out-of-tree modules from the run's kernel,
  never the host's `/boot`. Each `--module` `.ko` needs a sibling
  `.ko.debug`. A module kgdb could only find on the host is listed in
  `foreign_symbols` and makes the analysis inconclusive.
- Linux guests: `crash` with `vmlinux`, producing `crash.txt`. It loads the
  kernel's `lib/modules` unless explicit `--module` files are given; a
  sibling `.ko.debug` is optional.

The controller copies and hashes every module before loading it. Each run
also writes `analysis.json` with `analyzer`, `conclusive` and the module
hashes. If the analyzer is not installed on the host, `run analyze` fails
with a message naming the run directory that is ready for offline analysis.

Every response contains the protocol `version`, `ok`, `message`, and optional
`data`. A refusal that `--confirm` would lift also has `needs_confirm: true`:
get the user's approval before repeating the command with `--confirm`.
Treat `ok=false` as a stopped workflow and surface `message`; do not parse
human text to infer success.
