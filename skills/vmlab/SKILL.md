---
name: vmlab
description: Operate constrained, disposable FreeBSD and Linux virtual machines for kernel and device-driver testing on FreeBSD/bhyve or Linux/QEMU-KVM hosts. Use when an agent needs to create or boot a lab VM, capture its serial console, reproduce a guest kernel panic, preserve a crash dump or guest memory image, run kgdb or crash postmortem analysis, or inspect a test run without issuing unrestricted privileged commands.
---

# vmlab

Use only the `vmlab` client for lab operations. Do not invoke hypervisor or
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
     installed.

   Plan with them; do not discover limits by trial.
2. Inspect `template list`, `symbols list` and `vm list` (existing VMs and
   their phases). Each record has a `guest_os`
   (absent means `freebsd`). A template and symbol set must have the same
   guest OS. Register missing inputs only from an administrator-approved
   import root.
3. Start a disposable run with `run start NAME --template TEMPLATE --symbols
   SYMBOLS`. Add `--dump-method` only to override the default listed in
   [hosts.md](references/hosts.md). Add `--kernel-args` only for Linux guests.
4. Poll `run status NAME`. Use `vm logs NAME` for bounded serial, hypervisor
   and broker output; do not attach an interactive console merely to poll
   progress.
5. Use `vm ssh`, `vm push` and `vm pull` for routine control and file transfer
   while the guest network is healthy. Use `vm console` only for boot recovery,
   panic capture, or an interactive kernel debugger. It connects through the
   exclusive console broker, so serial logging continues during the session.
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
   - the symbol-manifest hash;
   - `conclusive` from `analysis.json`.
10. Use `run clean NAME` only after the artifacts are verified or the user says
    they are no longer needed.

Read [commands.md](references/commands.md) before constructing commands. Read
[hosts.md](references/hosts.md) for hypervisor-specific behavior and exit
reasons. When diagnosing a panic, read
[debugging-freebsd.md](references/debugging-freebsd.md) or
[debugging-linux.md](references/debugging-linux.md) for the guest OS.

## Apply safety rules

- Treat a failed or unknown state transition as evidence to inspect, not a
  reason to improvise a privileged repair.
- Never destroy a non-disposable VM without explicit user approval.
- Guests can install packages only when `host doctor` reports a passing
  `guest-proxy` check; their SSH sessions then have the proxy variables, and
  apt, dnf and pkg are already configured. Without it, tell the user packages
  must be built into the template or pushed in. Never try to give a guest
  network access another way (routes, NAT, DNS, SSH forwarding).
- Never enable passthrough unless the exact device is already allowlisted by
  the administrator. Use `B/S/F` selectors on bhyve and `DDDD:BB:SS.F`
  addresses on QEMU. Passthrough also requires host boot-time reservation or
  vfio-pci binding.
- Keep GDB listeners on loopback. Use an SSH tunnel for remote access.
- Do not open nmdm devices, QEMU serial sockets or QMP sockets directly. The
  console broker must remain the sole owner so interactive input cannot steal
  bytes from panic capture.
- Prefer graceful stop. Use force poweroff or reset only when the requested
  experiment requires it or the guest cannot respond. On QEMU, `vm stop
  --force` of a panicked `guest-memory` VM discards its memory; collect first.
- Do not clear or reuse a dump device until collection has succeeded.
- Do not claim a dump matches a kernel unless its recorded symbol manifest was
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
