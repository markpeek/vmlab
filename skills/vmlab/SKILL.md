---
name: vmlab
description: Operate constrained, disposable FreeBSD and Linux virtual machines for kernel and device-driver testing on FreeBSD/bhyve or Linux/QEMU-KVM hosts. Use when an agent needs to create or boot a lab VM (optionally with a TPM 2.0, a 9P share, a GDB stub or package access through the lab proxy), capture its serial console, reproduce a guest kernel panic, preserve a crash dump or guest memory image, run kgdb or crash postmortem analysis, or inspect a test run without issuing unrestricted privileged commands.
---

# vmlab

Use only the `vmlab` client for lab operations; building a template image with
bricoler is the exception ([commands.md](references/commands.md)). Do not invoke hypervisor or
host tools directly. That includes `bhyve`, `bhyvectl`, `qemu-system-*`, QMP or
serial sockets, `ip`, `ifconfig`, ZFS, `mdconfig`, `losetup`, `mount`,
`savecore`, `kgdb`, `crash` or `makedumpfile`. The controller validates
resource ownership and records exact state transitions. The workflow below is
the same on every host and guest.

## Start a crash-capture run

1. Run `vmlab --json host doctor` and stop if any check fails. Read
   `data.capabilities`:
   - `hypervisor`: `bhyve` or `qemu`;
   - `guest_os`: the guest systems the host supports;
   - `dump_methods`: how crashes can be captured;
   - `analyzers`: whether `kgdb` (FreeBSD guests) or `crash` (Linux guests) is
     installed;
   - `gdb_stub`: whether `--gdb-port` can expose a loopback GDB stub;
   - `tpm`: the TPM types VMs can have (`["swtpm"]`, or empty);
   - `architectures`: guest architectures and how they run, such as
     `{"amd64": "hardware", "i386": "hardware", "arm64": "emulated"}`. A template and kernel
     must share one (`arch`, absent means `amd64`).
   - `hypervisors`: for each architecture, the hypervisors `--hypervisor`
     can choose and how they run it, such as
     `{"amd64": {"bhyve": "hardware", "qemu": "emulated"}}`. Use qemu on a
     bhyve host to compare QEMU's devices with bhyve's, for example a
     guest's 9P client against QEMU's 9P server and bhyve's.
   - `limits`: the default vCPUs and memory and any administrator limits
     (`max_cpus`, `max_memory`, `max_running_memory`, and bhyve's
     `vmm_max_cpus`). Size `--cpus` and `--memory` within them. Data disk
     limits are `max_data_disks` (0: none allowed), `max_data_disk_size`
     and `max_data_disk_total`.
   - `network`: `modes` (`lab`, plus `outbound` when the host offers it) and
     `outbound.allowed` for you. Being allowed is not the user's consent;
     see the outbound rules below.

   Plan with them; do not discover limits by trial.
2. Inspect `template list`, `kernel list` and `vm list` (existing VMs and
   their phases). Each record has a `guest_os`
   (absent means `freebsd`). A template and kernel must have the same
   guest OS. A FreeBSD template's `root_fs` is `ufs` or `zfs`; a `zfs` one
   boots by seed provisioning and needs a kernel with ZFS (`zfs.ko` or
   built in). Leave `--provisioning` to its default unless the user asks.
   Register missing inputs only from an administrator-approved
   import root. When no FreeBSD template matches the user's source tree, offer
   to build one with bricoler (see [commands.md](references/commands.md)).
3. Start a disposable run with `run start NAME --template TEMPLATE --kernel
   KERNEL`, or `--build DIR` to follow a kernel build tree. Add `--dump-method` only to override the default listed in
   [hosts.md](references/hosts.md). Add `--kernel-args` only for Linux guests.
4. Poll `run status NAME`. Use `vm logs NAME` for bounded serial, hypervisor
   and broker output; do not attach an interactive console merely to poll
   progress.
5. Use `vm wait NAME --ssh` to learn when the guest is ready, then `vm ssh`,
   `vm push` and `vm pull` for routine control and file transfer
   while the guest network is healthy. Use `vm console` only for boot recovery,
   panic capture, or an interactive kernel debugger. It connects through the
   exclusive console broker, so serial logging continues during the session.
   For a test suite or any command that runs longer than an SSH session
   should be held open, use `run test NAME -- COMMAND` (see
   `references/commands.md`): it runs the command detached, waits, pulls
   `--result` files, and reports `passed`, `failed`, `panicked`, `rebooted`,
   `stopped` or `timeout`. Report its outcome, `summary.json`'s warnings and the
   collected run, and read the pulled report rather than trusting the exit
   status alone (`run-kyua` exits 0 when tests fail).
6. Treat driver deployment and testing as separate from recovery. If a panic
   occurs, notify the user and keep the live debugging choice open:
   - attach the console for DDB (FreeBSD);
   - use an already configured loopback GDB endpoint;
   - or proceed to collection.

   Do not automatically reboot or collect while an interactive debugger may
   still be needed.
7. Collect according to the VM's `dump_method` (shown by `vm status`):
   - `dump-disk` (FreeBSD) and `kdump` (Linux): wait until serial shows the
     dump finished and the VM has stopped, then `run collect NAME`.
   - `guest-memory` (Linux on QEMU): the panicked guest stays running with
     `guest_state: "guest-panicked"`. `run collect NAME` saves its memory and
     then stops it. If the guest panicked without pausing (no pvpanic driver),
     collect while it is still running.
8. Run `run analyze NAME`, adding `--module PATH` for out-of-tree modules. If
   the doctor listed no analyzer for this guest OS, skip analysis and report
   the collected run directory as ready for offline analysis.
9. Report:
   - the run directory;
   - the panic string;
   - the faulting thread;
   - the first useful stack frames;
   - the driver or module involved;
   - the kernel manifest hash and `booted` kernel;
   - `conclusive` from `analysis.json`.
10. Use `run clean NAME` only after the artifacts are verified or the user says
    they are no longer needed.

## Use optional VM features

Each is chosen at `vm create` and needs the host support shown; `run start`
accepts only `--tpm`, `--guest-debug` and `--hypervisor`, so create the VM
explicitly for the others. Ask for one only when the task needs it; see
[commands.md](references/commands.md) for details.

| Feature | Option | Needs | Use for |
|---|---|---|---|
| TPM 2.0 | `--tpm swtpm` | `capabilities.tpm` lists `swtpm` | Measured boot, attestation, TPM-backed keys or NV storage. State persists until destroy; PCRs reset each boot; `vm tpm reset` re-manufactures it |
| 9P share | `--share-9p` | nothing extra | Moving build outputs in and results out without SSH |
| GDB stub | `--gdb-port PORT` | `capabilities.gdb_stub` | Live kernel debugging from the host, on loopback only |
| Guest debug files | `--guest-debug` | FreeBSD guest | A debugger inside the guest; `run analyze` does not need it |
| Package access | none (host setting) | passing `guest-proxy` check | `pkg`, `apt` or `dnf` through the administrator's proxy |
| PCI passthrough | `--passthrough SELECTOR` | device in the administrator's allowlist | Testing a driver against real hardware |
| QEMU emulation | `--hypervisor qemu` | `capabilities.hypervisors` lists qemu as `emulated` for the architecture | Comparing QEMU's devices with bhyve's, such as its 9P server with lib9p; much slower, and no passthrough, TPM or `vm stats` |

Guest-side support is the template's job: for example, a TPM needs the
guest's TPM driver and `tpm2-tools`. When the template lacks it, tell the
user rather than working around it.

Read [commands.md](references/commands.md) before constructing commands. Read
[hosts.md](references/hosts.md) for hypervisor-specific behavior and exit
reasons. When diagnosing a panic, read
[debugging-freebsd.md](references/debugging-freebsd.md) or
[debugging-linux.md](references/debugging-linux.md) for the guest OS.

## Apply safety rules

- Treat a failed or unknown state transition as evidence to inspect, not a
  reason to improvise a privileged repair.
- Never destroy a non-disposable VM, or `vm tpm reset` it, without explicit
  user approval.
- `run list` is safe. Run `run remove` only after the user approves the
  exact runs and their size, since runs hold crash dumps that can't be
  recovered; pass `--confirm` (without it the command only previews and
  exits 2).
- To test a kernel change, run `vm build` on the user's VM and restart it. Don't
  register a kernel or create a VM per build, and don't `kernel remove`,
  `vm set-kernel` or `vm set` without the user's approval.
- Add data disks (`--disk SIZE`) only when the user asked for a storage test
  or approves them, and size them to the test: they are sparse but can fill
  the host's pool as the guest writes. Find them in the guest by serial
  (FreeBSD: the disk whose `diskinfo -s` ident is `vmlab-dataN`; Linux:
  `/dev/disk/by-id/virtio-vmlab-dataN`).
- Outbound network (`--network outbound`) gives a guest running an
  untrusted kernel internet access from the host's address:
  - Never pass it on `vm create`, `run start` or `vm set` unless the user
    asked for outbound access for this task, or you asked and they said
    yes. `outbound.allowed` in doctor is permission, not consent.
  - When asking, say why the task needs it (sources, git, a test that needs
    the internet, packages beyond the proxy) and offer the alternatives
    first: the proxy, `vm push`, or building it into the template.
  - Consent covers this task and these VMs only.
  - Pass `--network lab` explicitly otherwise, so a `network = "outbound"`
    default in the user's `client.toml` doesn't apply to VMs you make.
  - Report `network: outbound` with the results of a run that had it.
  - Treat a refusal as final: don't look for another way out.
- Guests can install packages only when `host doctor` reports a passing
  `guest-proxy` check; their SSH sessions then have the proxy variables, and
  apt, dnf and pkg are already configured. Without it, tell the user packages
  must be built into the template or pushed in. Never try to give a guest
  network access another way (routes, NAT, DNS, SSH forwarding).
- Never enable passthrough unless the exact device is already allowlisted by
  the administrator. Use `B/S/F` selectors on bhyve and `DDDD:BB:SS.F`
  addresses on QEMU. Passthrough also requires host boot-time reservation or
  vfio-pci binding.
- Treat emulated VMs (`emulated: true`) as a weak boundary: use them only for
  kernels the user trusts. Results about timing, memory ordering or hardware
  drivers there are not evidence about real hardware. They have no
  passthrough, TPM or `vm stats`; their 9P share is served by QEMU.
- Keep GDB listeners on loopback. Use an SSH tunnel for remote access.
- Do not open nmdm devices, QEMU serial sockets or QMP sockets directly. The
  console broker must remain the sole owner so interactive input cannot steal
  bytes from panic capture.
- Prefer graceful stop. Use force poweroff or reset only when the requested
  experiment requires it or the guest cannot respond. On QEMU, `vm stop
  --force` of a panicked `guest-memory` VM discards its memory; collect first.
- Do not clear or reuse a dump device until collection has succeeded.
- Do not claim a dump matches a kernel unless its recorded kernel manifest was
  used by analysis.

## Interpret failures

- A hypervisor exit does not by itself prove a guest panic. Correlate
  `exit_reason` and `exit_status` with serial output and dump availability.
- Preserve logs if startup partially succeeds. Socket, tap, console, firmware,
  or disk errors often precede the hypervisor's final message.
- Treat analyzer symbol warnings, unreadable cores, or `conclusive: false` as
  an inconclusive analysis, not a clean result.
- Escalate controller safety rejections, such as an unavailable dump method or
  a guest OS mismatch, to the user or administrator. Do not bypass the
  allowlist.
